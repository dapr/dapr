/*
Copyright 2025 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/ordering"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	"github.com/dapr/dapr/pkg/messages"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
)

func (o *orchestrator) handleInvoke(ctx context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
	if req.GetMessage() == nil {
		return nil, errors.New("message is nil in request")
	}

	// A worker may connect or disconnect while the method runs: every check
	// in this call sees the same value, so the response's fallback header
	// describes the path the method took.
	_, unpin := o.pinFallback()
	defer unpin()
	o.dropFallbackCache(ctx)

	method := req.GetMessage().GetMethod()
	data := req.GetMessage().GetData().GetValue()

	// AddWorkflowEvent encodes the operation in its HistoryEvent payload, and
	// the orchestrator processes the same parsed event for its own logic.
	// Unmarshal once here, share with both the access policy check and
	// addWorkflowEvent.
	var parsedAddEvent *backend.HistoryEvent
	if method == todo.AddWorkflowEventMethod {
		var ev backend.HistoryEvent
		if err := proto.Unmarshal(data, &ev); err != nil {
			return nil, fmt.Errorf("failed to unmarshal AddWorkflowEvent HistoryEvent: %w", err)
		}
		parsedAddEvent = &ev
	}

	// Likewise a CreateWorkflowInstance request, shared by
	// createWorkflowInstance and the staged operation metric.
	var parsedCreate *backend.CreateWorkflowInstanceRequest
	if method == todo.CreateWorkflowInstanceMethod {
		var cr backend.CreateWorkflowInstanceRequest
		if err := proto.Unmarshal(data, &cr); err != nil {
			return nil, fmt.Errorf("failed to unmarshal createWorkflowInstanceRequest: %w", err)
		}
		parsedCreate = &cr
	}

	if err := o.checkAccessPolicy(ctx, method, data, parsedAddEvent, nil, req.GetMetadata()); err != nil {
		return nil, err
	}
	if err := o.checkParentCaller(parsedCreate, req.GetMetadata()); err != nil {
		return nil, err
	}
	if err := o.checkScheduleCaller(parsedCreate, req.GetMetadata()); err != nil {
		return nil, err
	}

	// Create the InvokeMethodRequest
	imReq, err := invokev1.FromInternalInvokeRequest(req)
	if err != nil {
		return nil, fmt.Errorf("failed to create InvokeMethodRequest: %w", err)
	}
	defer imReq.Close()

	policyDef := o.resiliency.ActorPostLockPolicy(o.actorType, o.actorID)
	policyRunner := resiliency.NewRunner[*internalsv1pb.InternalInvokeResponse](ctx, policyDef)
	msg := imReq.Message()
	return policyRunner(func(ctx context.Context) (*internalsv1pb.InternalInvokeResponse, error) {
		resData, fallback, err := o.executeMethod(ctx, msg.GetMethod(), req.GetMetadata(), msg.GetData().GetValue(), parsedAddEvent, parsedCreate)
		if err != nil {
			return nil, err
		}

		res := &internalsv1pb.InternalInvokeResponse{
			Status: &internalsv1pb.Status{
				Code: http.StatusOK,
			},
			Message: &commonv1pb.InvokeResponse{
				Data: &anypb.Any{
					Value: resData,
				},
			},
		}

		// Tell the caller the instance does not advance until it moves to a
		// daprd with an executor, so it does not wait for a state change.
		if fallback {
			common.SetFallback(res)
			o.fallbackServed(ctx, method, parsedCreate, parsedAddEvent)
		}

		return res, nil
	})
}

// executeMethod runs an invoked method, and reports whether a fallback host
// served it: this daprd, or for a fork the daprd of the rerun's new instance.
// A purge completes at once wherever it runs, so it is never reported.
func (o *orchestrator) executeMethod(ctx context.Context, methodName string, meta map[string]*internalsv1pb.ListStringValue, request []byte, parsedAddEvent *backend.HistoryEvent, parsedCreate *backend.CreateWorkflowInstanceRequest) ([]byte, bool, error) {
	log.Debugf("Workflow actor '%s': invoking method '%s'", o.actorID, methodName)

	if o.actorState == nil {
		return nil, false, messages.ErrActorRuntimeNotFound
	}

	// A create or purge can leave a row the settled record would match.
	o.settled = nil

	fallback := o.isFallback()
	switch methodName {
	case todo.CreateWorkflowInstanceMethod:
		return nil, fallback, o.createWorkflowInstance(ctx, parsedCreate)

	case todo.AddWorkflowEventMethod:
		return nil, fallback, o.addWorkflowEvent(ctx, parsedAddEvent, senderFromMetadata(meta))

	case todo.PurgeWorkflowStateMethod:
		return nil, false, o.purgeWorkflowState(ctx, meta)

	case todo.RecursivePurgeWorkflowStateMethod:
		data, err := o.recursivePurgeWorkflowState(ctx, meta)
		return data, false, err

	case todo.ForkWorkflowHistory:
		// The caller waits on the new instance, which may be hosted by
		// another daprd.
		served, err := o.forkWorkflowHistory(ctx, request, meta)
		return nil, served, backoff.Permanent(err)

	case todo.RerunWorkflowInstance:
		return nil, fallback, backoff.Permanent(o.rerunWorkflowInstanceRequest(ctx, request))

	default:
		return nil, false, fmt.Errorf("no such method: %s", methodName)
	}
}

func (o *orchestrator) handleReminder(ctx context.Context, reminder *actorapi.Reminder) error {
	log.Debugf("Workflow actor '%s': invoking reminder '%s'", o.actorID, reminder.Name)

	switch {
	// Must precede the new-event prefix arm: the janitor shares the prefix
	// deliberately (mixed-version routing) but has its own no-op semantics.
	case reminder.Name == janitorReminderName:
		return o.runJanitor(ctx, reminder)

	case strings.HasPrefix(reminder.Name, reminderPrefixStart),
		strings.HasPrefix(reminder.Name, reminderPrefixNewEvent),
		strings.HasPrefix(reminder.Name, reminderPrefixTimer),
		reminder.Name == reminderCascadeTerminate,
		reminder.Name == reminderNameParentNotify:
		return o.runWorkflowFromReminder(ctx, reminder)

	case ordering.IsRelease(reminder.Name):
		// Judged on the stored state: the cache may trail the life the
		// release is for.
		o.invalidateCachedState()
		state, _, err := o.loadInternalState(ctx)
		if err != nil {
			return err
		}
		if live, rerr := o.ordering.Release(ctx, reminder, state); !live || rerr != nil {
			return rerr
		}
		return o.runWorkflowFromReminder(ctx, reminder)

	case strings.HasPrefix(reminder.Name, common.ReminderPrefixActivityResult):
		var ev backend.HistoryEvent
		// The Scheduler lets any app in the namespace create a reminder
		// under this name on this actor. Only an activity result belongs
		// here, plus the child failure this app synthesises for itself
		// (failTaskViaReminder): anything else (a raised event, a
		// termination, a timer firing that the persistable inbox cannot
		// hold, a payload that is no HistoryEvent at all) is acked and
		// dropped, whoever sent it. Failing it instead would have the
		// retry-forever policy refire it for good, since no retry can
		// change what the payload is.
		if err := proto.Unmarshal(reminder.Data.GetValue(), &ev); err != nil {
			log.Warnf("Workflow actor '%s': dropping activity-result reminder '%s' from app '%s': payload is not a HistoryEvent: %v", o.actorID, reminder.Name, reminder.SourceAppID, err)
			return nil
		}
		_, _, isResolution := activityResolution(&ev)
		isChild := ev.GetChildWorkflowInstanceCompleted() != nil || ev.GetChildWorkflowInstanceFailed() != nil
		ownChild := isChild && (reminder.SourceAppID == "" || reminder.SourceAppID == o.appID)
		if !isResolution && !ownChild {
			log.Warnf("Workflow actor '%s': dropping activity-result reminder '%s' from app '%s': payload is not an activity result (%T)", o.actorID, reminder.Name, reminder.SourceAppID, ev.GetEventType())
			return nil
		}
		sender := completionSender{
			parentExecutionID: common.ActivityResultParentExecutionID(reminder.Name),
			appID:             reminder.SourceAppID,
			acceptsRefusal:    true,
		}
		err := o.addWorkflowEvent(ctx, &ev, sender)
		// A result of an execution whose save failed is refused like one
		// whose scheduling is still committing: the turn that runs again
		// saves that execution, and a later fire is admitted.
		if common.IsSchedulingNotDurable(err) || common.IsResultForOtherExecution(err) {
			// This reminder IS the retry chain for the refusal, and it
			// retries forever, so each fire drops the cache and reads again
			// across the store's lag. Bounded, though: a completion whose
			// scheduling is still committing resolves within the commit
			// timeout, and one still refused past it is not ahead of its row
			// but a straggler no history will ever admit. Unbounded, it is a
			// permanent storm of full state loads under the turn lock.
			//
			// The timestamp is stamped by the host that ran the activity, so
			// it is read against another clock; at this granularity skew is
			// noise, and an event carrying none reads as ancient and is
			// dropped, which is the safe direction. The creator chooses the
			// stamp, though, and any app in the namespace may create this
			// reminder: a stamp far in the future would otherwise never
			// leave the window and keep the storm going forever, so one more
			// than the window ahead of this clock is as expired as one more
			// than the window behind it.
			o.invalidateCachedState()
			window := common.SchedulingDurableWindow()
			if common.IsResultForOtherExecution(err) {
				// The activity actor kept its success, so a turn that runs
				// again within InflightCacheTTL follows the cached call and
				// leaves this reminder as the result's only copy: refuse it
				// until that turn's save is past its own bound too.
				window += common.InflightCacheTTL()
			}
			if age := time.Since(ev.GetTimestamp().AsTime()); -window < age && age < window {
				return err
			}
			// Past the bound this fire is the last word, and the refusal was
			// judged on whatever history the actor held: judge once more on
			// the reload the invalidate above forces before giving up.
			err = o.addWorkflowEvent(ctx, &ev, sender)
			if common.IsSchedulingNotDurable(err) || common.IsResultForOtherExecution(err) {
				log.Warnf("Workflow actor '%s': dropping activity-result reminder '%s', its scheduling did not become durable: %v", o.actorID, reminder.Name, err)
				return nil
			}
			// Anything else the re-judge produced belongs to the arm below.
		}
		if errors.Is(err, api.ErrInstanceNotFound) {
			// The instance is gone (purged or never existed): ack so the scheduler
			// deletes this one-shot reminder. It is created with a retry-forever
			// failure policy, so an unclassified error here refires it every second
			// indefinitely; a batch of such orphans (activities completing across an
			// instance purge under placement churn) measurably degrades the whole
			// host.
			log.Warnf("Workflow actor '%s': dropping activity-result reminder '%s' for a purged instance", o.actorID, reminder.Name)
			return nil
		}
		return err

	default:
		return fmt.Errorf("unable to handle reminder '%s' for workflow actor '%s': unknown reminder type", reminder.Name, o.actorID)
	}
}

// runJanitor handles a fire of the per-instance janitor backstop reminder
// (WorkflowsFastPath). Semantics: self-delete against purged or
// terminal instances; cheap no-op (WITHOUT deactivating, so idle instances
// do not thrash the activation cache every period) when the inbox holds
// nothing a turn can consume (it may hold early results kept until their step
// is scheduled); drive a normal turn when inbox rows are pending, which is
// the recovery event the janitor exists for.
func (o *orchestrator) runJanitor(ctx context.Context, reminder *actorapi.Reminder) error {
	state, _, err := o.loadInternalState(ctx)
	if err != nil {
		return err
	}

	if state == nil {
		o.deleteJanitor(ctx)
		return nil
	}

	if rst := o.rstate; runtimestate.IsCompleted(rst) {
		// Settle before self-deleting: the janitor owns recovery of anything
		// lost after a terminal commit, including across a restart.
		if serr := o.settleTerminal(ctx, state, rst, true); serr != nil {
			return fmt.Errorf("janitor terminal path: %w", serr)
		}
		o.deleteJanitor(ctx)
		return nil
	}

	if onlyUnscheduled(state.History, state.Inbox) {
		// Mirror the empty-inbox stale-cache guard of runWorkflow: a peer
		// host may have written an inbox row since this cache was loaded
		// (a zombie writer racing an activation). Only a store read can see
		// it, but paying a full state load every period for every idle
		// instance is the dominant janitor cost, so the probe backs off
		// exponentially across consecutive no-op fires (1st, 2nd, 4th, 8th,
		// then every 8th). Recovery of that rare double-failure window
		// degrades from one period to at most eight; any real activity
		// resets the cadence.
		o.janitorIdleFires++
		n := o.janitorIdleFires
		if n <= 2 || n == 4 || n%8 == 0 {
			o.invalidateCachedState()
			state, _, err = o.loadInternalState(ctx)
			if err != nil {
				return err
			}
			if state == nil {
				o.deleteJanitor(ctx)
				return nil
			}
		}
	}

	if onlyUnscheduled(state.History, state.Inbox) {
		// No inbox row a turn can consume, but the instance may have in-flight
		// activities whose only durable re-driver is this janitor (their
		// run-activity reminder is elided under
		// WorkflowsFastPath). Stalled workflows are excluded:
		// re-dispatching would replay the condition that stalled them.
		if o.rstate.GetStalled() == nil {
			if o.redispatchSuppressed() {
				// Recent life: in-flight activities are covered by their live
				// executions and the next period re-checks. Firing the re-dispatch
				// machinery against a merely-slow instance replays full-cost turns
				// through the scheduler (the measured collapse amplifier); a genuinely
				// idle-stalled instance goes stale within one period and re-dispatches
				// below.
				diag.DefaultWorkflowMonitoring.WorkflowLocalActivity(ctx, diag.StatusJanitorRedispatchSuppressed)
				return nil
			}
			// Completions held for folding suppress the re-dispatch of their
			// tasks below, on the assumption their senders are alive and
			// re-driving. At a placement handoff that assumption breaks both
			// ways at once: the sender dies with its pod before re-delivering,
			// and the arming drive of the folding turn is lost (a wakeCtx
			// cancellation window, or a drive that exhausted its retries).
			// The completion is then captive in memory with no
			// driver at all, and this fire is the only thing that ever runs on
			// the instance. Drive a turn: runWorkflow folds pending
			// completions into its commit even with an empty inbox, restoring
			// at-most-one-period recovery for captive completions.
			if len(o.foldPending) > 0 {
				o.janitorIdleFires = 0
				diag.DefaultWorkflowMonitoring.WorkflowLocalWake(ctx, diag.StatusJanitorFoldRecovered)
				return o.runWorkflowFromReminder(ctx, reminder)
			}
			if unresolved := unresolvedScheduledTasks(state, foldedEvents(o.foldPending)); len(unresolved) > 0 {
				o.redispatchActivities(ctx, state, unresolved)
			}
		}
		return nil
	}

	// Pending inbox with no drive in sight: this fire IS the recovery.
	o.janitorIdleFires = 0
	diag.DefaultWorkflowMonitoring.WorkflowLocalWake(ctx, diag.StatusJanitorRecovered)
	return o.runWorkflowFromReminder(ctx, reminder)
}

func (o *orchestrator) runWorkflowFromReminder(ctx context.Context, reminder *actorapi.Reminder) error {
	completed, err := o.runWorkflow(ctx, reminder)
	if o.rstate != nil && completed != todo.RunCompletedTrue && runtimestate.IsCompleted(o.rstate) {
		// The state is terminal, but the turn did not report RunCompletedTrue:
		// the work after the terminal save failed, and the driving reminder
		// retries it. Release the cached state graph right here: the history is
		// the heavy part of a resident completed actor, and dropping it in-turn
		// frees the memory with no teardown machinery, no channel, and no race
		// with the drive-loop reclaim handshake.
		// The actor SHELL stays until a later turn reports RunCompletedTrue, or
		// until the factory's idle reaper sweeps it; post-completion client
		// calls (status, purge) reload the terminal state from the store.
		o.invalidateCachedState()
	}
	if completed == todo.RunCompletedTrue && (o.rstate == nil || runtimestate.IsCompleted(o.rstate)) {
		// Deactivate terminal (or unknown-state) workflows: on the turn that
		// completes the workflow, and on later empty-inbox acks. A call that
		// got this actor from the table before the deactivation is refused as
		// closed, and the built-in retry policy of the router calls the new
		// actor at once. A live workflow acking an empty-inbox reminder
		// (routine after batched turns) stays resident: its next event arrives
		// shortly and the cached state saves a full history reload. Residency
		// is bounded by the factory idle reaper; placement churn and host
		// shutdown still halt resident actors.
		if o.settled != nil && o.lockWaiters.Load() > 0 {
			// The exception: while calls wait behind this ack, typically the
			// rest of a fan-out's wake-ups, a settled terminal instance stays
			// resident, holding only its record instead of the history, so they
			// ack without a full load.
			o.invalidateCachedState()
		} else {
			defer o.deactivate(o, deactivationReasonWorkflowDriven)
		}
	}

	// We delete the reminder on success and on non-recoverable errors.
	// Returning nil signals that we want the execution to be retried in the next period interval
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		log.Warnf("Workflow actor '%s': execution timed-out and will be retried later: '%v'", o.actorID, err)
		return err
	case errors.Is(err, context.Canceled):
		log.Warnf("Workflow actor '%s': execution was canceled (process shutdown?) and will be retried later: '%v'", o.actorID, err)
		return err
	case wferrors.IsRecoverable(err):
		log.Warnf("Workflow actor '%s': execution failed with a recoverable error and will be retried later: '%v'", o.actorID, err)
		return err
	default: // Other error
		log.Errorf("Workflow actor '%s': execution failed with an error: %v", o.actorID, err)
		return err
	}
}
