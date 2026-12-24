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
	"slices"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/dedup"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/signing"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	staterrors "github.com/dapr/dapr/pkg/runtime/wfengine/state/errors"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
)

const (
	reminderPrefixStart    = "start"
	reminderPrefixNewEvent = "new-event"
	reminderPrefixTimer    = "timer-"
	// Created on each child workflow actor by a recursively-terminated parent,
	// carrying the ExecutionTerminated event as reminder data.
	reminderCascadeTerminate = "cascade-terminate"
)

// completionSender identifies the child delivering a completion: its instance
// ID and the parent execution it was created under. Zero for senders that
// carry neither. appID is the app that created an activity result reminder,
// as verified by the Scheduler; empty when the path carries no verified
// creator.
type completionSender struct {
	instanceID        string
	parentExecutionID string
	appID             string
	// callerAppID is the app the request came from, as authenticated by the
	// sidecar that received it; empty for a call from this app.
	callerAppID string
	// namedAppID is the app the sender named as its own, unverified; set by
	// a parent terminating its children.
	namedAppID string
	// acceptsRefusal marks a sender that understands
	// ErrResultForOtherExecution.
	acceptsRefusal bool
}

// admitOutcome is the completion-admission decision for an inbound event.
type admitOutcome uint8

const (
	admitDrop      admitOutcome = iota // ack without effect, or reject with err (zero value)
	admitDuplicate                     // already recorded: re-drive the wake-up only
	admitInbox                         // persist to the durable inbox, then drive
	admitFold                          // hold in memory for the next turn's commit
)

// admission is classifyEvent's verdict, applied by admitEvent.
type admission struct {
	outcome admitOutcome
	reason  string     // acked drop: why the completion is never consumed
	err     error      // rejected drop: returned to the sender instead of an ack
	pending *foldEntry // duplicate of a held completion: the entry a retry joins
	// unauthorized marks a reason-drop of a result from an app that did not
	// run the task: it says nothing about the real result still in flight.
	unauthorized bool
}

// classifyEvent decides how e is admitted against the loaded state. It does
// no I/O and mutates nothing. canFold is the WorkflowsFastPath
// AddWorkflowEvent entry and alone may yield admitFold.
func (o *orchestrator) classifyEvent(e *backend.HistoryEvent, state *wfenginestate.State, sender completionSender, canFold bool) admission {
	// Any app in the namespace can reach AddWorkflowEvent, with or without
	// an access policy. Only the event types a peer legitimately delivers
	// are admitted: everything else (ExecutionCompleted, TaskScheduled,
	// TimerFired, ...) is written by this workflow's own turn, and accepting
	// one from the wire would let a sender author the instance's history.
	if !isDeliverableEvent(e) {
		return admission{err: status.Errorf(codes.InvalidArgument, "workflow actor '%s': event type %T cannot be delivered to a workflow", o.actorID, e.GetEventType())}
	}

	if state == nil {
		log.Errorf("Workflow actor '%s': cannot add event to workflow as state has been purged. Ignoring event.", o.actorID)
		return admission{err: api.ErrInstanceNotFound}
	}

	isActivity := e.GetTaskCompleted() != nil || e.GetTaskFailed() != nil
	isChild := e.GetChildWorkflowInstanceCompleted() != nil || e.GetChildWorkflowInstanceFailed() != nil

	// A tombstoned workflow (unsigned tamper marker at the end of history)
	// rejects completions with ErrInstanceNotFound, which the activity actor
	// and the child's completion dispatch treat as terminal, so senders stop
	// re-delivering to a workflow that will never accept the result. Other
	// event types (RaiseEvent, terminate, etc.) still flow through.
	if (isActivity || isChild) && state.HasTamperMarker() {
		log.Debugf("Workflow actor '%s': dropping completion event for tombstoned workflow", o.actorID)
		return admission{err: api.ErrInstanceNotFound}
	}

	// A completed parent can never consume a child completion. Ack it here
	// rather than queueing a turn: the terminal path would re-issue the
	// recursive terminate and the child would re-send.
	if isChild && runtimestate.IsCompleted(o.rstate) {
		return admission{reason: "the workflow has completed"}
	}

	// Only reject user events when the workflow is stalled.
	if o.rstate.GetStalled() != nil && e.GetEventRaised() != nil {
		return admission{err: api.ErrStalled}
	}

	// A parent terminating its children names itself. An instance recorded as
	// a child in the sender's history which is not its child (a rerun copies
	// child IDs its caller chose) is left alone.
	if e.GetExecutionTerminated() != nil && sender.instanceID != "" &&
		!o.isParent(state, sender.instanceID, o.senderAppID(sender.callerAppID, sender.namedAppID)) {
		log.Warnf("Workflow actor '%s': ignoring terminate from workflow '%s', which is not its parent", o.actorID, sender.instanceID)
		return admission{reason: "the sender is not its parent"}
	}

	// A child re-sends its completion on stray fires and after failures, and
	// task ids restart on ContinueAsNew: a completion for task N from any
	// instance other than the child this generation created for N, or from a
	// child or activity a different execution created or dispatched, is a
	// straggler from a previous generation and is acked without effect.
	if sender.instanceID != "" {
		if created := childCreatedFor(state.History, e); created != nil && created.GetInstanceId() != sender.instanceID {
			return admission{reason: "the task's current child is '" + created.GetInstanceId() + "'"}
		}
	}
	if sender.parentExecutionID != "" {
		if cur := o.getExecutionStartedEvent(state).GetWorkflowInstance().GetExecutionId().GetValue(); cur != "" && cur != sender.parentExecutionID {
			return admission{reason: reasonOtherExecution}
		}
	}

	// Fold only sender-retried ACTIVITY completions against a healthy,
	// running instance. Child completions must not fold: the child publishes
	// under its own turn lock, which can deadlock against a parent turn
	// dispatching back into it. An empty history never scheduled an activity,
	// and a held entry would pin its sender against a state only the
	// unstartable classification can settle. A completion whose scheduling
	// is not in history yet cannot fold either: nothing in the turn would
	// match it.
	taskID, execID, isResolution := activityResolution(e)
	scheduledEvent := state.FindHistoryEventByID(taskID)
	scheduled := scheduledEvent.GetTaskScheduled()
	hold := canFold && isActivity && o.rstate.GetStalled() == nil && scheduled != nil

	// An activity result may only come from the app the task was dispatched
	// to, or from this workflow's own app (failTaskViaReminder synthesises a
	// failure for a remote dispatch). The Scheduler lets any app in the
	// namespace create an activity-result reminder on this workflow actor,
	// but it verifies the creator's identity, so a result from any other app
	// is forged and is acked without effect.
	if sender.appID != "" && isResolution && scheduled != nil && sender.appID != o.appID {
		expected := scheduledEvent.GetRouter().GetTargetAppID()
		if expected == "" {
			expected = o.appID
		}
		if sender.appID != expected {
			return admission{reason: "it was sent by app '" + sender.appID + "' but the task was dispatched to '" + expected + "'", unauthorized: true}
		}
	}

	// Drop completion events whose resolution is already in history or the
	// inbox; otherwise an inbox redelivery (e.g. an activity actor reminder
	// firing twice during pod migration) would pin the workflow in a replay/spin
	// loop. A duplicate re-drives the wake-up so an inbox row whose wake-up
	// failed to arm is not stranded, but a completed workflow never processes
	// its inbox again: it acks the duplicate instead (after confirming the
	// cache), since re-arming would turn every late redelivery, thousands after
	// a fan-out whose activities re-ran, into a reminder create, a fire and a
	// turn.
	if dedup.IsDuplicateCompletion(e, state.History, state.Inbox) {
		if runtimestate.IsCompleted(o.rstate) {
			return admission{reason: reasonDuplicateOfCompleted}
		}
		log.Debugf("Workflow actor '%s': dropping duplicate completion already in history/inbox; re-driving the wake-up", o.actorID)
		return admission{outcome: admitDuplicate}
	}

	// A redelivered RaiseEvent (e.g. an AddWorkflowEvent retried under
	// placement churn) keeps its ingestion timestamp, so it matches by (name,
	// timestamp). Distinct RaiseEvents get distinct timestamps at ingestion
	// (Actors.uniqueEventTimestamp) even when raced onto the same nanosecond.
	if dedup.IsDuplicateExternalEvent(e, state.History, state.Inbox) {
		if runtimestate.IsCompleted(o.rstate) {
			return admission{reason: reasonDuplicateOfCompleted}
		}
		log.Debugf("Workflow actor '%s': dropping duplicate external event already present in history/inbox; re-driving the wake-up so the inbox row is not stranded", o.actorID)
		return admission{outcome: admitDuplicate}
	}

	// A completion this history proves can never be consumed is acknowledged
	// and dropped: the sender has nothing to gain by re-delivering it, and
	// the activity contract is at-least-once, so a result the workflow will
	// not use is the sender's to discard.
	if reason := activityDrop(state, taskID, execID, isResolution, scheduled); reason != "" {
		return admission{reason: reason}
	}
	// A result from another app for a task this history has not scheduled
	// yet cannot be checked against its dispatch target, and once in the
	// inbox it would be consumed, creator unchecked, when the task is
	// scheduled. Refuse it as not yet durable: the sender re-delivers while
	// the scheduling may still be committing, and gives up past the window.
	if sender.appID != "" && isResolution && scheduled == nil && sender.appID != o.appID {
		return admission{err: wferrors.NewRecoverable(fmt.Errorf("task %d from app '%s': %w", taskID, sender.appID, common.ErrSchedulingNotDurable))}
	}
	if !hold {
		return admission{outcome: admitInbox}
	}

	// A retry of a completion still only held in memory must NOT be acked
	// yet: the retry chain is the durability until the folding turn commits,
	// so it joins the pending entry's resolution.
	if pending := o.foldPendingEntry(e); pending != nil {
		log.Debugf("Workflow actor '%s': joining retry to the pending fold entry; re-driving the wake-up", o.actorID)
		return admission{outcome: admitDuplicate, pending: pending}
	}
	return admission{outcome: admitFold}
}

// reasonDuplicateOfCompleted acks a redelivered event a completed workflow
// already recorded.
const reasonDuplicateOfCompleted = "it duplicates an event of the completed workflow"

const reasonOtherExecution = "it was created or dispatched under another execution"

// admitEvent runs the completion-admission decision for an inbound event and
// applies its outcome. With canFold (the WorkflowsFastPath AddWorkflowEvent
// entry) a held event's entry is returned for the caller to wait on after
// releasing the actor lock; nil, nil means the outcome completed inline.
func (o *orchestrator) admitEvent(ctx context.Context, e *backend.HistoryEvent, sender completionSender, canFold bool) (*foldEntry, error) {
	fresh := o.state == nil
	state, _, err := o.loadInternalState(ctx)
	if err != nil {
		return nil, err
	}

	a := o.classifyEvent(e, state, sender, canFold)
	if a.err != nil {
		return nil, a.err
	}
	if a.reason != "" {
		// Acknowledge a completion this workflow will never consume only
		// after confirming the cache it was judged on is current: a child
		// clears its pending notification on this ack.
		if !fresh {
			if err = o.confirmCachedState(ctx, state); err != nil {
				return nil, err
			}
		}
		// The result is no longer in flight, whether this workflow consumed
		// it or dropped it, so a completed instance's ID becomes reusable.
		// Not for a forged one: the task's real result is still in flight,
		// and releasing the guard here would let the forger recreate the
		// instance under it. Nor for a duplicate: its first delivery already
		// released the guard, which a later activity may hold by now.
		if !a.unauthorized && a.reason != reasonDuplicateOfCompleted && (e.GetTaskCompleted() != nil || e.GetTaskFailed() != nil) {
			o.activityResultAwaited.CompareAndSwap(true, false)
		}
		log.Debugf("Workflow actor '%s': dropping completion (sender '%s'): %s", o.actorID, sender.instanceID, a.reason)
		if a.reason == reasonOtherExecution && (e.GetTaskCompleted() != nil || e.GetTaskFailed() != nil) &&
			sender.acceptsRefusal && sender.parentExecutionID == o.generationExecutionID(state, state.Generation+1) {
			// The result of the next generation, which a ContinueAsNew turn
			// whose save failed started (see pinGenerationExecutionID). Not an
			// ack: the activity actor must not keep its success, so the turn
			// that runs again runs the activity again. A result of an execution
			// the history moved past is still acked, so its duplicates follow
			// the cached call.
			return nil, common.ErrResultForOtherExecution
		}
		return nil, nil
	}
	if a.outcome == admitDuplicate {
		if err = o.driveNewEvent(ctx, e, state); err != nil {
			return nil, err
		}
		return a.pending, nil
	}

	// Absorbs the signer cert into state; the inbox save or the folding
	// turn's commit persists it alongside the event.
	err = o.verifyAndAbsorbAttestation(ctx, state, e)
	// As above, a result attested by the wrong app is forged and keeps the
	// guard.
	if !errors.Is(err, signing.ErrSignerNotDispatchTarget) && (e.GetTaskCompleted() != nil || e.GetTaskFailed() != nil) {
		o.activityResultAwaited.CompareAndSwap(true, false)
	}
	if err != nil {
		return nil, err
	}

	if a.outcome == admitFold {
		return o.foldSubmit(ctx, e, state), nil
	}

	// Save the inbox event BEFORE arming its wake-up (see driveNewEvent).
	// The wake-up is due in the past, so it fires immediately; under
	// placement rebalance another host may fire it, see no inbox row, ack
	// SUCCESS and lose the reminder, while the sender already saw nil and
	// stopped retrying: the row would commit with no driver. Saving first
	// makes a failed arm recoverable instead: the sender sees the error and
	// re-delivers, which classifies as admitDuplicate and re-creates the
	// wake-up by deterministic name. The wake-up targets the local actor
	// (o.appID), never router.SourceAppID, which for cross-app events is
	// the sender's app.
	log.Debugf("Workflow actor '%s': adding event to the workflow inbox", o.actorID)
	state.AddToInbox(e)
	if err := o.signAndSaveState(ctx, state); err != nil {
		return nil, err
	}
	return nil, o.driveNewEvent(ctx, e, state)
}

// addWorkflowEvent admits an inbound event on the durable inbox path.
func (o *orchestrator) addWorkflowEvent(ctx context.Context, e *backend.HistoryEvent, sender completionSender) error {
	_, err := o.admitEvent(ctx, e, sender, false)
	return err
}

// verifyAndAbsorbAttestation verifies any attestation on the incoming event
// against the signed history and Sentry trust anchors, absorbs the signer
// certificate into the ext-sigcert table, and strips it from the event.
// Unmatched completions are dropped; genuine verification failures tombstone
// the workflow. Both return ErrInstanceNotFound so the sender stops
// re-delivering. No-op when signing is disabled; locally-authored synthetic
// failures are exempt (no attestation by design).
func (o *orchestrator) verifyAndAbsorbAttestation(ctx context.Context, state *wfenginestate.State, e *backend.HistoryEvent) error {
	if o.isLocalSyntheticFailure(e) {
		return nil
	}
	verr := o.signing.VerifyInboxAttestation(ctx, state, e)
	if verr == nil {
		return nil
	}

	// Reclassify against durable truth before acting: a stale cache can make
	// a legitimate completion look tampered or unmatched, the unknown-id drop
	// below is terminal for the sender, and tombstoning is permanent. Load
	// failures are retryable; the fresh verdict and state drive the decision.
	// Verify a clone so nothing is observably mutated.
	opts := o.stateOptions()
	fresh, lerr := wfenginestate.LoadWorkflowState(ctx, o.actorState, o.actorID, opts)
	if lerr != nil {
		// A verification failure from the durable load is independent
		// confirmation of tampering, not a transient condition: tombstone
		// rather than retry forever.
		var verifyErr *staterrors.VerificationError
		if errors.As(lerr, &verifyErr) {
			log.Warnf("Workflow actor '%s': durable state failed verification while classifying an attestation failure, tombstoning workflow: %s", o.actorID, lerr)
			condemned := fresh
			if condemned == nil {
				condemned = state
			}
			if _, _, terr := o.tombstoneTamperedState(ctx, opts, condemned, lerr); terr != nil {
				return terr
			}
			return api.ErrInstanceNotFound
		}
		return wferrors.NewRecoverable(fmt.Errorf("failed to reload state to classify attestation failure (%s): %w", verr, lerr))
	}
	if fresh == nil {
		// Purged since the cached load: nothing to protect.
		return api.ErrInstanceNotFound
	}
	clone, _ := proto.Clone(e).(*backend.HistoryEvent)
	if clone == nil {
		return wferrors.NewRecoverable(errors.New("failed to clone event to classify attestation failure"))
	}
	fverr := o.signing.VerifyInboxAttestation(ctx, fresh, clone)
	if fverr == nil {
		log.Warnf("Workflow actor '%s': attestation verification failed against cached state but passed against durable state; refreshing cache and asking the sender to retry: %s", o.actorID, verr)
		o.invalidateCachedState()
		return wferrors.NewRecoverable(fmt.Errorf("%s: %w", verr, common.ErrSchedulingNotDurable))
	}

	// Not tampering: ContinueAsNew resets history and a rolled-back save can
	// retract a scheduling row, so drop the unmatched completion like the
	// unsigned path does (stripUnmatchedResolutions). Nothing is persisted,
	// so a forged completion gains an attacker nothing.
	if errors.Is(fverr, signing.ErrUnknownTaskScheduledID) {
		// Dispatch precedes save, so a completion whose scheduling the
		// durable history does not record yet may be ahead of its own row
		// rather than unmatched: ask the sender to re-deliver. activityDrop
		// has already acked anything this history proves unconsumable, so
		// reaching here with no event at all at that id is the ahead-of-row
		// case.
		if taskID, _, ok := activityResolution(e); ok && fresh.FindHistoryEventByID(taskID) == nil {
			log.Infof("Workflow actor '%s': completion for task %d has no scheduled task in signed history yet; asking the sender to retry", o.actorID, taskID)
			return wferrors.NewRecoverable(fmt.Errorf("task %d (%s): %w", taskID, fverr, common.ErrSchedulingNotDurable))
		}
		log.Warnf("Workflow actor '%s': dropping completion with no matching scheduled task in signed history: %s", o.actorID, fverr)
		if errors.Is(fverr, signing.ErrSignerNotDispatchTarget) {
			return fmt.Errorf("%w: %w", signing.ErrSignerNotDispatchTarget, api.ErrInstanceNotFound)
		}
		return api.ErrInstanceNotFound
	}

	log.Warnf("Workflow actor '%s': attestation verification failed, tombstoning workflow: %s", o.actorID, fverr)
	if _, _, terr := o.tombstoneTamperedState(ctx, opts, fresh, fverr); terr != nil {
		return terr
	}
	return api.ErrInstanceNotFound
}

// isDeliverableEvent reports whether e is an event another party may deliver
// to this workflow: a client operation (raise, terminate, suspend, resume),
// an activity result or a child workflow result. Every other event type is
// only ever produced by this workflow's own turn.
func isDeliverableEvent(e *backend.HistoryEvent) bool {
	switch e.GetEventType().(type) {
	case *protos.HistoryEvent_EventRaised,
		*protos.HistoryEvent_ExecutionTerminated,
		*protos.HistoryEvent_ExecutionSuspended,
		*protos.HistoryEvent_ExecutionResumed,
		*protos.HistoryEvent_TaskCompleted,
		*protos.HistoryEvent_TaskFailed,
		*protos.HistoryEvent_ChildWorkflowInstanceCompleted,
		*protos.HistoryEvent_ChildWorkflowInstanceFailed:
		return true
	}
	return false
}

// activityResolution returns the task id and TaskExecutionId an activity
// completion resolves; ok is false for every other event.
func activityResolution(e *backend.HistoryEvent) (taskID int32, execID string, ok bool) {
	switch {
	case e.GetTaskCompleted() != nil:
		return e.GetTaskCompleted().GetTaskScheduledId(), e.GetTaskCompleted().GetTaskExecutionId(), true
	case e.GetTaskFailed() != nil:
		return e.GetTaskFailed().GetTaskScheduledId(), e.GetTaskFailed().GetTaskExecutionId(), true
	}
	return 0, "", false
}

// activityDrop reports why an activity completion can never be consumed by
// this history, or "" when it still may: its task is scheduled under a
// different TaskExecutionId (ContinueAsNew resets task ids, so the completion
// resolves a superseded scheduling); its task is absent while the history
// already holds an id at or beyond it (ids are assigned in sequence per
// generation, so a still-landing save cannot carry it); or the workflow has
// completed.
// An absent task below every recorded id may still be committing.
// scheduled is the TaskScheduled recorded for taskID, or nil: the caller has
// already paid for that lookup, and the history scan is linear.
func activityDrop(state *wfenginestate.State, taskID int32, execID string, isResolution bool, scheduled *protos.TaskScheduledEvent) string {
	if !isResolution {
		return ""
	}
	if scheduled != nil {
		if execID != "" && scheduled.GetTaskExecutionId() != "" && scheduled.GetTaskExecutionId() != execID {
			return fmt.Sprintf("it resolves a superseded scheduling of task %d", taskID)
		}
	} else if passedID(state.History, taskID) {
		return fmt.Sprintf("this generation passed id %d without scheduling a task", taskID)
	}
	if state.IsCompleted() {
		return "the workflow has completed"
	}
	return ""
}

// passedID reports whether events hold an event ID at or beyond id. IDs are
// assigned in sequence per generation, so a generation that has passed id
// without scheduling the step it names never will.
func passedID(events []*backend.HistoryEvent, id int32) bool {
	return slices.ContainsFunc(events, func(e *backend.HistoryEvent) bool { return e.GetEventId() >= id })
}

// childCreatedFor returns the ChildWorkflowInstanceCreated event this
// history holds for the task a child completion resolves, or nil.
func childCreatedFor(history []*backend.HistoryEvent, e *backend.HistoryEvent) *protos.ChildWorkflowInstanceCreatedEvent {
	var taskID int32
	switch {
	case e.GetChildWorkflowInstanceCompleted() != nil:
		taskID = e.GetChildWorkflowInstanceCompleted().GetTaskScheduledId()
	case e.GetChildWorkflowInstanceFailed() != nil:
		taskID = e.GetChildWorkflowInstanceFailed().GetTaskScheduledId()
	default:
		return nil
	}
	for _, h := range history {
		if c := h.GetChildWorkflowInstanceCreated(); c != nil && h.GetEventId() == taskID {
			return c
		}
	}
	return nil
}

// senderFromMetadata extracts the delivering child's or activity's identity
// from request metadata; zero for senders that do not carry it.
func senderFromMetadata(md map[string]*internalsv1pb.ListStringValue) completionSender {
	first := func(key string) string {
		if v, ok := md[key]; ok && len(v.GetValues()) > 0 {
			return v.GetValues()[0]
		}
		return ""
	}
	return completionSender{
		instanceID:        first(todo.MetadataSenderInstanceID),
		parentExecutionID: first(todo.MetadataParentExecutionID),
		callerAppID:       workflowacl.CallerAppID(md),
		namedAppID:        namedAppID(md),
		acceptsRefusal:    first(todo.MetadataAcceptsResultRefusal) == strconv.FormatBool(true),
	}
}
