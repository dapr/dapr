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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/pendingstart"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
)

func (o *orchestrator) runWorkflow(ctx context.Context, reminder *actorapi.Reminder) (todo.RunCompleted, error) {
	state, _, err := o.loadInternalState(ctx)
	if err != nil {
		// Treat load failures as recoverable so the reminder is retried.
		// LoadWorkflowState already separates VerificationError (tombstoned
		// inside loadInternalState) from transient store failures. Anything
		// reaching here is a store-read or unmarshal failure — under
		// transient state-store pressure (latency, partial bulk response)
		// the same load will succeed on retry. Returning RunCompletedTrue
		// here would let the reminder system delete the wake-up handle and
		// strand the workflow.
		return todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("error loading internal state: %w", err))
	}
	if state == nil {
		// The assumption is that someone manually deleted the workflow state. This is non-recoverable.
		log.Warnf("No workflow state found for actor '%s', terminating execution", o.actorID)
		return todo.RunCompletedTrue, nil
	}
	// Read before the engine runs, which mutates the cached runtime state in
	// place: a notification is owed only by the turn that completes the
	// instance, so a later stray event on a settled child does not re-arm a
	// delivered one.
	wasCompleted := runtimestate.IsCompleted(o.rstate)

	if strings.HasPrefix(reminder.Name, "timer-") && !runtimestate.IsCompleted(o.rstate) {
		var durableTimer backend.DurableTimer
		if err = reminder.Data.UnmarshalTo(&durableTimer); err != nil {
			// Likely the result of an incompatible durable task timer format change.
			// This is non-recoverable.
			return todo.RunCompletedTrue, err
		}

		if durableTimer.GetGeneration() < state.Generation {
			log.Infof("Workflow actor '%s': ignoring durable timer from previous generation '%v'", o.actorID, durableTimer.GetGeneration())
			return todo.RunCompletedFalse, nil
		}

		timerEvent := durableTimer.GetTimerEvent()
		// Validate the timer event is actually a TimerFired event. A crafted
		// reminder could contain arbitrary event types to inject into the inbox.
		if timerEvent.GetTimerFired() == nil {
			return todo.RunCompletedTrue, fmt.Errorf("workflow actor '%s': timer reminder contains non-TimerFired event type %T", o.actorID, timerEvent.GetEventType())
		}
		// timer fired event is precreated at the moment of creating the timer
		// set the timestamp to now so it is accurately recorded in the history
		timerEvent.Timestamp = timestamppb.Now()
		state.Inbox = append(state.Inbox, timerEvent)
	}

	// A recursively-terminated parent delivers its cascade via this reminder,
	// carrying the ExecutionTerminated event as data (see terminateChildren).
	// Feed it into the inbox like a fired timer; if the workflow is already
	// terminal the redelivery is skipped and the reminder deleted.
	if reminder.Name == reminderCascadeTerminate && !runtimestate.IsCompleted(o.rstate) {
		var cascadeEvent backend.HistoryEvent
		if err = reminder.Data.UnmarshalTo(&cascadeEvent); err != nil {
			return todo.RunCompletedTrue, err
		}
		// Validate the event type. A crafted reminder could contain arbitrary
		// event types to inject into the inbox.
		if cascadeEvent.GetExecutionTerminated() == nil {
			return todo.RunCompletedTrue, fmt.Errorf("workflow actor '%s': cascade-terminate reminder contains non-ExecutionTerminated event type %T", o.actorID, cascadeEvent.GetEventType())
		}
		// Only a child workflow is terminated by its parent, and this reminder
		// only comes from a parent on this app. An instance recorded as a
		// child in another workflow's history without being one (a rerun
		// copies child IDs its caller chose) is left alone.
		if parent := o.getExecutionStartedEvent(state).GetParentInstance(); parent == nil || cmp.Or(parent.GetAppID(), o.appID) != o.appID {
			log.Warnf("Workflow actor '%s': dropping cascade-terminate reminder: not a child workflow of this app", o.actorID)
			return todo.RunCompletedTrue, nil
		}
		cascadeEvent.Timestamp = timestamppb.Now()
		state.Inbox = append(state.Inbox, &cascadeEvent)
	}

	if len(state.Inbox) == 0 && !runtimestate.IsCompleted(o.rstate) {
		// The in-memory cache may be stale: during a placement cluster failure
		// daprds will roll over the actor, so a peer host may have written a new
		// inbox event to the store since our cache was last updated. Drop the
		// cache and reload from the store before declaring this a no-op. Acking
		// SUCCESS off a stale empty inbox would tell the scheduler to delete the
		// job and strand the workflow on the durable event that's actually sitting
		// in the store. Skip when the cached rstate is terminal: a finished
		// workflow can't gain new inbox events, and the empty inbox below is just
		// the retention-recovery path.
		o.invalidateCachedState()
		state, _, err = o.loadInternalState(ctx)
		if err != nil {
			return todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("failed to reload state on empty-inbox path: %w", err))
		}
		if state == nil {
			log.Warnf("No workflow state found for actor '%s' after reload, terminating execution", o.actorID)
			return todo.RunCompletedTrue, nil
		}
	}

	if len(state.Inbox) == 0 {
		// This can happen after multiple events are processed in batches; there
		// may still be reminders around for some of those already processed
		// events.
		// If the workflow is terminal, attempt retention reminder creation
		// idempotently. This recovers a workflow whose completion was persisted in
		// a prior run but whose retention reminder Create RPC was lost (e.g.
		// scheduler pod killed mid-call). createRetentionReminder uses a
		// deterministic name, so re-creating an already-existing retention
		// reminder is a no-op overwrite.
		// Read once: a re-send below saves, and a failed metadata refresh
		// after that save drops the cached runtime state.
		rst := o.rstate
		completed := runtimestate.IsCompleted(rst)
		if completed {
			// A failure nacks the driving reminder; any driver other than the
			// dedicated retry reminder also arms it.
			if serr := o.settleTerminal(ctx, state, rst, reminder.Name != reminderNameParentNotify); serr != nil {
				return todo.RunCompletedFalse, serr
			}
		}
		log.Debugf("Workflow actor '%s': ignoring run request for reminder '%s' because the workflow inbox is empty", o.actorID, reminder.Name)
		return todo.RunCompletedTrue, nil
	}

	var esHistoryEvent *backend.HistoryEvent
	for _, e := range state.Inbox {
		if es := e.GetExecutionStarted(); es != nil {
			esHistoryEvent = e
			if esHistoryEvent.Router == nil {
				// Set the source app ID for cross-app routing in durabletask-go
				esHistoryEvent.Router = &protos.TaskRouter{
					SourceAppID: o.appID,
				}
			}
			break
		}
	}

	rs := o.rstate
	wi := &backend.WorkflowWorkItem{
		InstanceID: api.InstanceID(rs.GetInstanceId()),
		NewEvents:  state.Inbox,
		RetryCount: -1, // TODO
		State:      rs,
		Properties: make(map[string]any, 1),
	}

	wi.IncomingHistory = state.IncomingHistory

	workflowName := o.getExecutionStartedEvent(state).GetName()
	if reason, description, oversize := o.workflowPayloadOversize(ctx, state, workflowName); oversize {
		return todo.RunCompletedFalse, o.stallWorkflow(ctx, state, rs, reason, description)
	}
	// Executing workflow code is a one-way operation. We must wait for the app code to report its completion, which
	// will trigger this callback channel.
	callback := make(chan bool, 1)
	wi.Properties[todo.CallbackChannelProperty] = callback
	// Setting diagnoseStatus to failed by default to record metrics for non-recoverable errors.
	diagnoseStatus := diag.StatusFailed
	if rs != nil && runtimestate.IsCompleted(rs) {
		// If workflow is already completed, set executionStatus to empty string
		// which will skip recording metrics for this execution.
		diagnoseStatus = ""
	}
	// Request to execute workflow
	log.Debugf("Workflow actor '%s': scheduling workflow execution with instanceId '%s'", o.actorID, wi.InstanceID)
	// Schedule the workflow execution by signaling the backend
	// Snapshot o.rstate before the engine runs. The engine shares wi.State
	// with o.rstate (same pointer) and may overwrite it during ContinueAsNew
	// (*s = *newState in the applier). If the engine fails, we restore the
	// snapshot so the cached state remains consistent with the store.
	var rstateSnapshot *backend.WorkflowRuntimeState
	if o.rstate != nil {
		rstateSnapshot = proto.Clone(o.rstate).(*backend.WorkflowRuntimeState)
	}

	// TODO: @joshvanl remove.
	err = o.scheduler(ctx, wi)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("timed-out trying to schedule a workflow execution - this can happen if there are too many in-flight workflows or if the workflow engine isn't running: %w", err))
		}
		return todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("failed to schedule a workflow execution: %w", err))
	}

	o.recordWorkflowSchedulingLatency(ctx, esHistoryEvent, workflowName)
	wfExecutionElapsedTime := float64(0)

	defer func() {
		if diagnoseStatus != "" {
			diag.DefaultWorkflowMonitoring.WorkflowExecutionEvent(ctx, workflowName, diagnoseStatus)
			diag.DefaultWorkflowMonitoring.WorkflowExecutionLatency(ctx, workflowName, diagnoseStatus, wfExecutionElapsedTime)
		}
	}()

	select {
	case <-ctx.Done(): // caller is responsible for timeout management
		// The engine may have partially mutated o.rstate via the shared
		// wi.State pointer before the context was cancelled. Restore the
		// snapshot so the cached state stays consistent with the store.
		o.rstate = rstateSnapshot
		diagnoseStatus = diag.StatusRecoverable
		return todo.RunCompletedFalse, ctx.Err()
	case completed := <-callback:
		if !completed {
			// The engine abandoned this work item (e.g. MaxContinueAsNewCount
			// exceeded, or the execution result was lost). The engine's
			// ContinueAsNew tight-loop may have overwritten o.rstate via the
			// shared wi.State pointer (*s = *newState in the applier). If CAN
			// progress was made, persist the newest generation as a pending
			// start, exactly like a fresh creation: empty history, its
			// ExecutionStarted in the inbox followed by any carryover
			// (unprocessed EventRaised events from the CAN state), and a start
			// reminder to drive it. The consumed inbox is discarded: it holds
			// the previous generation's events, and re-delivering those into
			// the new generation lets a stale resolution be persisted ahead of
			// an operation of the new generation that reuses its event ID.
			// Keeping the generation's ExecutionStarted in history instead
			// would leave the retry with an empty inbox and nothing to run.
			// If no CAN progress was made (non-CAN failure), restore the
			// pre-engine snapshot so the cached state stays consistent.
			if wi.State.GetContinuedAsNew() {
				canNewEvents := wi.State.GetNewEvents()
				var startEvent *backend.HistoryEvent
				var carryover []*backend.HistoryEvent
				for _, e := range canNewEvents {
					switch {
					case e.GetExecutionStarted() != nil:
						startEvent = e
					case e.GetEventRaised() != nil:
						carryover = append(carryover, e)
					}
				}
				if startEvent == nil && wi.State.GetStartEvent() != nil {
					startEvent = &protos.HistoryEvent{
						EventId:   -1,
						Timestamp: timestamppb.Now(),
						EventType: &protos.HistoryEvent_ExecutionStarted{
							ExecutionStarted: wi.State.GetStartEvent(),
						},
					}
				}
				if startEvent == nil {
					o.invalidateCachedState()
					return todo.RunCompletedFalse, errors.New("continued-as-new runtime state has no ExecutionStarted event")
				}

				// Apply the CAN reset (history, certificates, signatures)
				// without writing any of the new generation's events to
				// history: they are re-created when the pending start runs.
				wi.State.NewEvents = nil
				state.ApplyRuntimeStateChanges(wi.State)
				wi.State.NewEvents = canNewEvents

				state.ClearInbox()
				state.AddToInbox(startEvent)
				for _, e := range carryover {
					state.AddToInbox(e)
				}

				state.Generation++

				// The engine carries the propagation chain across CAN by
				// updating wi.IncomingHistory. Persist any change so the new
				// generation observes the chain on its next run.
				if wi.IncomingHistory != state.IncomingHistory {
					state.SetIncomingHistory(wi.IncomingHistory)
				}

				// Save BEFORE creating the wake-up reminder, mirroring
				// scheduleWorkflowStart: a reminder created first can fire on
				// another host before the save commits, ack SUCCESS off the
				// old state and be deleted, stranding the pending start.
				if err = o.signAndSaveState(ctx, state); err != nil {
					// signAndSaveState already invalidated the cache.
					return todo.RunCompletedFalse, err
				}

				// Drive the pending start like a fresh creation. The pending
				// start is already durable in the inbox; a recoverable error
				// FAILs this reminder invocation, so the driving reminder
				// refires and the reloaded state runs the new generation
				// normally. The cache is consistent with the store post-save,
				// so it is not invalidated.
				if err = o.assertStartReminder(ctx, startEvent); err != nil {
					return todo.RunCompletedFalse, wferrors.NewRecoverable(err)
				}
			} else {
				o.rstate = rstateSnapshot
			}
			diagnoseStatus = diag.StatusRecoverable
			return todo.RunCompletedFalse, wferrors.NewRecoverable(todo.ErrExecutionAborted)
		}
	}
	rs = wi.State

	if err = o.handleStalled(ctx, state, rs); err != nil {
		return todo.RunCompletedFalse, err
	}
	compactPatches(rs)
	o.stripUnmatchedResolutions(state, rs)

	// Reject a turn answered by a stale completion before any side effect;
	// the recoverable error retries the turn. ContinueAsNew turns are exempt
	// since their history was replaced and IDs restart.
	if !rs.GetContinuedAsNew() {
		if kind, id, stale := staleTurnDuplicate(state, rs); stale {
			log.Warnf("Workflow actor '%s': rejecting turn whose response re-creates committed %s operation '%d' (stale completion delivery adopted across turns); retrying the turn", o.actorID, kind, id)
			diag.DefaultWorkflowMonitoring.WorkflowLocalWake(ctx, diag.StatusStaleTurnRejected)
			o.invalidateCachedState()
			diagnoseStatus = diag.StatusRecoverable
			return todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("turn response re-creates committed %s operation %d; stale completion delivery rejected", kind, id))
		}
	}

	runtimeStatus := runtimestate.RuntimeStatus(rs)
	log.Debugf("Workflow actor '%s': workflow execution returned with status '%s' instanceId '%s'", o.actorID, runtimeStatus.String(), wi.InstanceID)

	// Increment the generation counter if the workflow used continue-as-new. Subsequent actions below
	// will use this updated generation value for their duplication execution handling.
	if rs.GetContinuedAsNew() {
		log.Debugf("Workflow actor '%s': workflow with instanceId '%s' continued as new", o.actorID, wi.InstanceID)
		state.Generation += 1
		// The engine carries the propagation chain across CAN by updating
		// wi.IncomingHistory. Persist any change so the new generation sees
		// the chain on its next run.
		if wi.IncomingHistory != state.IncomingHistory {
			state.SetIncomingHistory(wi.IncomingHistory)
		}
	}

	if !runtimestate.IsCompleted(rs) {
		// Delete timer reminders for WaitForSingleEvent timers where the event has
		// been received before the timer fired.
		if err = o.deleteCancelledEventTimers(ctx, rs); err != nil {
			diagnoseStatus = diag.StatusRecoverable
			return todo.RunCompletedFalse, wferrors.NewRecoverable(err)
		}

		if err = o.createTimers(ctx, rs.GetPendingTimers(), state.Generation); err != nil {
			diagnoseStatus = diag.StatusRecoverable
			return todo.RunCompletedFalse, wferrors.NewRecoverable(err)
		}
	}

	pendingTasks := rs.GetPendingTasks()

	// Process the outbound orchestrator events.
	var createWorkflows []*backend.WorkflowRuntimeStateMessage
	for _, msg := range rs.GetPendingMessages() {
		switch {
		case msg.GetHistoryEvent().GetExecutionStarted() != nil:
			createWorkflows = append(createWorkflows, msg)

		case msg.GetHistoryEvent().GetChildWorkflowInstanceCompleted() != nil, msg.GetHistoryEvent().GetChildWorkflowInstanceFailed() != nil:
			// The completion owed to the parent. Not dispatched here: the
			// terminal save records that it is owed and settleTerminal
			// rebuilds it from the committed history, so the first send and
			// every re-send are the same message.

		case msg.GetHistoryEvent().GetExecutionTerminated() != nil && runtimestate.IsCompleted(rs):
			// Recursive-terminate cascade messages. Not dispatched here as this
			// runs before the terminal state is persisted; terminateChildren
			// delivers them after the save in the completion block below.

		default:
			return todo.RunCompletedTrue, fmt.Errorf("workflow actor '%s': don't know how to process outbound message '%v'", o.actorID, msg)
		}
	}

	// Attach a fresh chunk-local signature + cert chain to the current-app
	// chunk of every outbound PropagatedHistory so the receiver can
	// cryptographically verify the chunk against this app's identity.
	// Lineage chunks from upstream apps are forwarded verbatim. No-op
	// when signing is disabled.
	//
	// Two sources of outbound PropagatedHistory:
	//   - wi.OutgoingHistory: keyed by action ID, used for activity
	//     dispatch (callActivities).
	//   - createWorkflows[i].PropagatedHistory: per child-workflow
	//     creation message, consumed by callCreateWorkflowStateMessage.
	for _, ph := range wi.OutgoingHistory {
		if err = o.signing.SignOutgoingPropagatedHistory(ph, o.appID); err != nil {
			return todo.RunCompletedFalse, err
		}
	}
	for _, msg := range createWorkflows {
		if err = o.signing.SignOutgoingPropagatedHistory(msg.GetPropagatedHistory(), o.appID); err != nil {
			return todo.RunCompletedFalse, err
		}
	}

	// Dispatch activities and messages, collecting failures.
	if o.messages == nil {
		return todo.RunCompletedFalse, errors.New("messages dispatcher is not initialized")
	}
	activityResult := o.callActivities(ctx, pendingTasks, state, rs, wi.OutgoingHistory)
	createResult := o.messages.CallCreateWorkflowStateMessage(ctx, createWorkflows)

	dispatchErr := errors.Join(activityResult.Err, createResult.Err)
	if dispatchErr != nil {
		if errors.Is(dispatchErr, errPayloadSizeExceeded) {
			return todo.RunCompletedFalse, o.stallWorkflow(ctx, state, rs,
				protos.StalledReason_PAYLOAD_SIZE_EXCEEDED, dispatchErr.Error())
		}
		if len(state.History) == 0 && (hasRemoteTasks(pendingTasks) || hasRemoteMessages(createWorkflows)) {
			// Save state without the events that failed to dispatch so the
			// workflow transitions to RUNNING. Successfully dispatched items
			// keep their events in history so they are not re-dispatched on
			// retry. The inbox is preserved so the existing reminder retries
			// the full execution.
			allFailed := make(map[int32]struct{}, len(activityResult.FailedEventIDs)+len(createResult.FailedEventIDs))
			maps.Copy(allFailed, activityResult.FailedEventIDs)
			maps.Copy(allFailed, createResult.FailedEventIDs)

			// Temporarily replace rs.NewEvents with a filtered copy that excludes
			// failed dispatch events, then restore the original after
			// ApplyRuntimeStateChanges. This works because ApplyRuntimeStateChanges
			// reads rs.NewEvents by reference (via GetNewEvents()) and appends
			// directly to state.History. It does not copy or retain the slice.
			origNewEvents := rs.NewEvents
			filtered := origNewEvents[:0:0]
			for _, e := range origNewEvents {
				if isDispatchableEvent(e) {
					if _, failed := allFailed[e.GetEventId()]; failed {
						continue
					}
				}
				filtered = append(filtered, e)
			}
			rs.NewEvents = filtered
			state.ApplyRuntimeStateChanges(rs)
			rs.NewEvents = origNewEvents
			if saveErr := o.signAndSaveState(ctx, state); saveErr != nil {
				return todo.RunCompletedFalse, saveErr
			}
			diagnoseStatus = diag.StatusRecoverable
			return todo.RunCompletedFalse, wferrors.NewRecoverable(dispatchErr)
		}

		diagnoseStatus = diag.StatusRecoverable
		return todo.RunCompletedFalse, wferrors.NewRecoverable(dispatchErr)
	}

	state.ApplyRuntimeStateChanges(rs)
	state.ClearInbox()
	if !wasCompleted && runtimestate.IsCompleted(rs) && o.getExecutionStartedEvent(state).GetParentInstance() != nil {
		state.SetParentNotifyPending(true)
	}

	err = o.signAndSaveState(ctx, state)
	if err != nil {
		return todo.RunCompletedFalse, err
	}

	rstatus := runtimestate.RuntimeStatus(rs)
	if diagnoseStatus != "" {
		// If workflow is not completed, set executionStatus to empty string
		// which will skip recording metrics for this execution.
		diagnoseStatus = ""
		if runtimestate.IsCompleted(rs) {
			diagnoseStatus = executionStatusForRuntimeStatus(rstatus)
			wfExecutionElapsedTime = o.calculateWorkflowExecutionLatency(state)
		}
	}

	if runtimestate.IsCompleted(rs) {
		log.Infof("Workflow Actor '%s': workflow completed with status '%s' workflowName '%s'", o.actorID, rstatus, workflowName)
		// Everything after the save is idempotent and retried by the driving
		// reminder, or the janitor, on failure. Reminders are deleted after
		// it so a failure here keeps its retry.
		if err = o.settleTerminal(ctx, state, rs, true); err != nil {
			return todo.RunCompletedFalse, err
		}
		if hasUnfiredTimers(rs) {
			if err = o.deleteAllReminders(ctx); err != nil {
				return todo.RunCompletedFalse, err
			}
		}
		return todo.RunCompletedTrue, nil
	}

	return todo.RunCompletedFalse, nil
}

// executionStatusForRuntimeStatus maps a terminal workflow runtime status to
// the status label recorded on the workflow execution metrics. It is only
// meaningful for completed workflows. Completed maps to success and terminated
// to its own label; every other terminal status (in practice
// RUNTIME_STATUS_FAILED) is recorded as failed. The engine never assigns
// RUNTIME_STATUS_CANCELED to a top-level orchestration, so cancelled is
// unreachable; the default arm keeps any unexpected future terminal status
// accounted for rather than silently dropped.
func executionStatusForRuntimeStatus(status api.OrchestrationStatus) string {
	switch status {
	case api.RUNTIME_STATUS_COMPLETED:
		return diag.StatusSuccess
	case api.RUNTIME_STATUS_TERMINATED:
		return diag.StatusTerminated
	default:
		return diag.StatusFailed
	}
}

func (*orchestrator) calculateWorkflowExecutionLatency(state *wfenginestate.State) (wExecutionElapsedTime float64) {
	for _, e := range state.History {
		if os := e.GetWorkflowStarted(); os != nil {
			return diag.ElapsedSince(e.GetTimestamp().AsTime())
		}
	}
	return 0
}

func (*orchestrator) recordWorkflowSchedulingLatency(ctx context.Context, esHistoryEvent *backend.HistoryEvent, workflowName string) {
	if esHistoryEvent == nil {
		return
	}

	if esHistoryEvent.GetExecutionStarted() != nil {
		wfSchedulingLatency := float64(time.Since(pendingstart.DueTime(esHistoryEvent)).Milliseconds())
		diag.DefaultWorkflowMonitoring.WorkflowSchedulingLatency(ctx, workflowName, wfSchedulingLatency)
	}
}

// retentionReminderName is the single deterministic name used for every
// retention reminder. Keeping the name constant (rather than keying it on
// the terminal status) ensures the scheduler's overwrite-by-name semantics
// collapse re-scheduled runs of the same instance ID onto one retention
// reminder even if the terminal status differs between runs (e.g. run 1
// completed, run 2 terminated). The workflow's actual status is still
// recoverable via FetchWorkflowMetadata; only the scheduler key is now
// status-agnostic.
const retentionReminderName = "retention"

// handleRetention creates the retention reminder for a terminal workflow.
// The reminder name is deterministic, so this is safe to call repeatedly:
// the scheduler overwrites by name, leaving exactly one retention reminder
// per workflow. The dueTime is anchored to the workflow's completion time
// (not time.Now()) so retries on a transient scheduler failure converge to
// the same dueTime instead of pushing retention back on every attempt.
//
// One one-shot per instance is deliberate, not batched per app: this
// reminder is idempotently re-creatable from the instance's own durable
// state (the empty-inbox completion path above re-asserts it after a lost
// Create), while a shared per-appID bucket job would need a read-modify-write
// of job data that is not atomic with the completion save, with no durable
// per-instance anchor (and no completion-time index) to recover a lost join.
// settleTerminal runs what a completed instance owes after its terminal
// commit, idempotently, so every driver (the terminal turn, an empty-inbox
// fire) leaves the same state behind: the pending parent
// notification, the retention reminder and the recursive terminate. rst is
// read before the re-send, whose save may drop the cached runtime state.
func (o *orchestrator) settleTerminal(ctx context.Context, state *wfenginestate.State, rst *protos.WorkflowRuntimeState, arm bool) error {
	status := runtimestate.RuntimeStatus(rst)
	completedAt, err := runtimestate.CompletedTime(rst)
	if err != nil || completedAt.IsZero() {
		// Reported terminal without a completion time: fall back to now so
		// the retention reminder is still scheduled rather than dropped.
		completedAt = time.Now()
	}
	// Retention and the cascade first: an unreachable parent must not hold
	// them back, and both are idempotent re-asserts.
	if err = o.handleRetention(ctx, status, completedAt); err != nil {
		return wferrors.NewRecoverable(fmt.Errorf("failed to (re)create the retention reminder: %w", err))
	}
	if err = o.terminateChildren(ctx, state); err != nil {
		return wferrors.NewRecoverable(fmt.Errorf("failed to (re)deliver the recursive terminate to children: %w", err))
	}
	if state.ParentNotifyPending {
		return o.resendParentNotification(ctx, state, arm)
	}
	return nil
}

func (o *orchestrator) handleRetention(ctx context.Context, status protos.OrchestrationStatus, completedAt time.Time) error {
	if o.retentionPolicy == nil {
		return nil
	}

	var dueTime *time.Duration
	switch {
	case o.retentionPolicy.Completed != nil &&
		status == protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED:
		dueTime = o.retentionPolicy.Completed
	case o.retentionPolicy.Terminated != nil &&
		status == protos.OrchestrationStatus_ORCHESTRATION_STATUS_TERMINATED:
		dueTime = o.retentionPolicy.Terminated
	case o.retentionPolicy.Failed != nil &&
		status == protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED:
		dueTime = o.retentionPolicy.Failed
	case o.retentionPolicy.AnyTerminal != nil:
		dueTime = o.retentionPolicy.AnyTerminal
	}

	if dueTime == nil {
		return nil
	}

	log.Debugf("Workflow actor '%s': setting retention reminder for status '%s' with due time '%v'", o.actorID, status.String(), dueTime)
	_, err := o.createRetentionReminder(ctx, retentionReminderName, completedAt.Add(*dueTime))
	return err
}

// staleTurnDuplicate reports whether rs.NewEvents re-creates a task, timer or
// child operation already present in committed history with the same ID.
func staleTurnDuplicate(state *wfenginestate.State, rs *backend.WorkflowRuntimeState) (string, int32, bool) {
	kindOf := func(e *backend.HistoryEvent) string {
		switch {
		case e.GetTaskScheduled() != nil:
			return "task"
		case e.GetTimerCreated() != nil:
			return "timer"
		case e.GetChildWorkflowInstanceCreated() != nil:
			return "child"
		default:
			return ""
		}
	}

	created := make(map[string]struct{})
	var have bool
	for _, e := range rs.GetNewEvents() {
		if k := kindOf(e); k != "" {
			created[k+"/"+strconv.FormatInt(int64(e.GetEventId()), 10)] = struct{}{}
			have = true
		}
	}
	if !have {
		return "", 0, false
	}

	for _, e := range state.History {
		k := kindOf(e)
		if k == "" {
			continue
		}
		if _, ok := created[k+"/"+strconv.FormatInt(int64(e.GetEventId()), 10)]; ok {
			return k, e.GetEventId(), true
		}
	}
	return "", 0, false
}

// stripUnmatchedResolutions removes from rs.NewEvents any task or child
// workflow resolution event that resolves nothing: no matching TaskScheduled
// or ChildWorkflowInstanceCreated with the same event ID exists in persisted
// history or among this execution's new events. The app-side SDK silently
// ignores such events, so without this they would be persisted into history
// with no effect, where they poison dedup.IsDuplicateCompletion for a later
// operation that legitimately reuses the same event ID (the ID sequence resets
// on ContinueAsNew, so a straggler completion from an abandoned
// previous-generation child collides with the current generation's
// operations). Timer events are not stripped: stale timer firings are already
// rejected by the generation check on the timer reminder path.
func (o *orchestrator) stripUnmatchedResolutions(state *wfenginestate.State, rs *backend.WorkflowRuntimeState) {
	scheduledTaskIDs := make(map[int32]struct{})
	createdChildIDs := make(map[int32]struct{})
	index := func(events []*backend.HistoryEvent) {
		for _, e := range events {
			switch {
			case e.GetTaskScheduled() != nil:
				scheduledTaskIDs[e.GetEventId()] = struct{}{}
			case e.GetChildWorkflowInstanceCreated() != nil:
				createdChildIDs[e.GetEventId()] = struct{}{}
			}
		}
	}
	index(state.History)
	index(rs.GetNewEvents())

	matched := func(e *backend.HistoryEvent) bool {
		switch {
		case e.GetTaskCompleted() != nil:
			_, ok := scheduledTaskIDs[e.GetTaskCompleted().GetTaskScheduledId()]
			return ok
		case e.GetTaskFailed() != nil:
			_, ok := scheduledTaskIDs[e.GetTaskFailed().GetTaskScheduledId()]
			return ok
		case e.GetChildWorkflowInstanceCompleted() != nil:
			_, ok := createdChildIDs[e.GetChildWorkflowInstanceCompleted().GetTaskScheduledId()]
			return ok
		case e.GetChildWorkflowInstanceFailed() != nil:
			_, ok := createdChildIDs[e.GetChildWorkflowInstanceFailed().GetTaskScheduledId()]
			return ok
		default:
			return true
		}
	}

	events := rs.GetNewEvents()
	for _, e := range events {
		if matched(e) {
			continue
		}

		// At least one orphan: rebuild into a fresh backing array so callers
		// holding the original slice are unaffected.
		filtered := make([]*backend.HistoryEvent, 0, len(events)-1)
		for _, ev := range events {
			if !matched(ev) {
				log.Warnf("Workflow actor '%s': discarding resolution event %T that matches no operation scheduled in persisted history or in this execution (stale event from a previous generation?)", o.actorID, ev.GetEventType())
				continue
			}
			filtered = append(filtered, ev)
		}
		rs.NewEvents = filtered
		return
	}
}

// filterValidInboxEvents returns inbox events that pass validation. Result
// events (TaskCompleted/TaskFailed, ChildWorkflowInstanceCompleted/Failed)
// must match operations that were scheduled in signed history. Invalid events
// are dropped and logged.
func filterValidInboxEvents(state *wfenginestate.State) []*backend.HistoryEvent {
	// Build sets of scheduled operation event IDs from history.
	scheduledTaskIDs := make(map[int32]struct{})
	createdChildIDs := make(map[int32]struct{})
	for _, e := range state.History {
		switch {
		case e.GetTaskScheduled() != nil:
			scheduledTaskIDs[e.GetEventId()] = struct{}{}
		case e.GetChildWorkflowInstanceCreated() != nil:
			createdChildIDs[e.GetEventId()] = struct{}{}
		}
	}

	valid := make([]*backend.HistoryEvent, 0, len(state.Inbox))
	for _, e := range state.Inbox {
		// exhaustive linter will error here on missing types not implemented on
		// the switch.
		switch et := e.GetEventType().(type) {
		case *protos.HistoryEvent_TaskCompleted:
			taskID := et.TaskCompleted.GetTaskScheduledId()
			if _, ok := scheduledTaskIDs[taskID]; !ok {
				log.Warnf("Dropping injected inbox event: task result for task %d not scheduled in signed history", taskID)
				continue
			}
		case *protos.HistoryEvent_TaskFailed:
			taskID := et.TaskFailed.GetTaskScheduledId()
			if _, ok := scheduledTaskIDs[taskID]; !ok {
				log.Warnf("Dropping injected inbox event: task failure for task %d not scheduled in signed history", taskID)
				continue
			}
		case *protos.HistoryEvent_ChildWorkflowInstanceCompleted:
			taskID := et.ChildWorkflowInstanceCompleted.GetTaskScheduledId()
			if _, ok := createdChildIDs[taskID]; !ok {
				log.Warnf("Dropping injected inbox event: child workflow result for task %d not created in signed history", taskID)
				continue
			}
		case *protos.HistoryEvent_ChildWorkflowInstanceFailed:
			taskID := et.ChildWorkflowInstanceFailed.GetTaskScheduledId()
			if _, ok := createdChildIDs[taskID]; !ok {
				log.Warnf("Dropping injected inbox event: child workflow failure for task %d not created in signed history", taskID)
				continue
			}
		case *protos.HistoryEvent_EventRaised,
			*protos.HistoryEvent_TimerFired,
			*protos.HistoryEvent_ExecutionStarted,
			*protos.HistoryEvent_ExecutionTerminated,
			*protos.HistoryEvent_ExecutionResumed,
			*protos.HistoryEvent_ExecutionSuspended:
			// Legitimate inbox event types that do not correspond to a previously
			// scheduled operation.
		default:
			log.Warnf("Dropping injected inbox event: unknown event type %T", et)
			continue
		}
		valid = append(valid, e)
	}

	return valid
}
