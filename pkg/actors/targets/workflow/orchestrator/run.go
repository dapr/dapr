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
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/pendingstart"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/events"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/messages"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/ordering"
	"github.com/dapr/dapr/pkg/config"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	staterrors "github.com/dapr/dapr/pkg/runtime/wfengine/state/errors"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
)

// logEmptyInboxAck is logged by every ack of a wake-up with nothing to do.
const logEmptyInboxAck = "Workflow actor '%s': ignoring run request for reminder '%s' because the workflow inbox is empty"

func (o *orchestrator) runWorkflow(ctx context.Context, reminder *actorapi.Reminder) (completed todo.RunCompleted, err error) {
	// A held completion is consumed by a turn, never acked off the record.
	if o.settled != nil && len(o.foldPending) == 0 {
		unchanged, serr := o.settledUnchanged(ctx)
		if serr != nil {
			return todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("failed to confirm the settled terminal state: %w", serr))
		}
		if unchanged {
			log.Debugf(logEmptyInboxAck, o.actorID, reminder.Name)
			return todo.RunCompletedTrue, nil
		}
	}
	o.settled = nil

	var state *wfenginestate.State
	fresh := o.state == nil
	state, _, err = o.loadInternalState(ctx)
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

	if done, c, terr := o.injectTimerReminderEvent(ctx, reminder, state, fresh); done {
		return c, terr
	}

	// A recursively-terminated parent delivers its cascade via this reminder,
	// carrying the ExecutionTerminated event as data (see terminateChildren).
	// Feed it into the inbox like a fired timer; if the workflow is already
	// terminal the redelivery is skipped and the reminder deleted.
	if done, c, cerr := o.injectCascadeTerminateEvent(reminder, state); done {
		return c, cerr
	}

	state, emptyDone, emptyCompleted, emptyErr := o.handleEmptyInbox(ctx, reminder, state, fresh)
	if emptyDone {
		return emptyCompleted, emptyErr
	}

	var esHistoryEvent *backend.HistoryEvent
	for _, e := range state.Inbox {
		if es := e.GetExecutionStarted(); es != nil {
			esHistoryEvent = e
			if esHistoryEvent.GetRouter() == nil {
				// Set the source app ID for cross-app routing in durabletask-go
				esHistoryEvent.Router = &protos.TaskRouter{
					SourceAppID: o.appID,
				}
			}
			break
		}
	}

	state, startDone, startCompleted, startErr := o.classifyStartability(ctx, state, esHistoryEvent)
	if startDone {
		return startCompleted, startErr
	}
	run, term := ordering.Gate(reminder, state)
	if term != nil {
		if err = o.ordering.TerminateQueued(ctx, state, term); err != nil {
			return todo.RunCompletedFalse, err
		}
		diag.DefaultWorkflowMonitoring.WorkflowExecutionEvent(ctx, esHistoryEvent.GetExecutionStarted().GetName(), executionStatusForRuntimeStatus(api.RUNTIME_STATUS_TERMINATED))
		// Settled from what was just saved: the cache may be dropped by a
		// failed read-back after the save.
		if err = o.settleTerminal(ctx, state, runtimestate.NewWorkflowRuntimeState(o.actorID, state.CustomStatus, state.History), true); err != nil {
			return todo.RunCompletedFalse, err
		}
		if o.fastPath || o.janitorAsserted.Load() {
			o.deleteJanitor(ctx)
		}
		return todo.RunCompletedTrue, nil
	}
	if !run {
		return todo.RunCompletedTrue, nil
	}

	// Take any held completions into this turn (WorkflowsFastPath):
	// they ride the turn's single Multi into history and their senders are
	// acked only if that commit happens. Any outcome that does not commit
	// them nacks the senders back into their retry chains. Overflow beyond
	// the per-turn cap (and anything submitted after this take) re-arms a
	// drive so it is folded by a follow-up turn.
	folded := o.foldTake(state.Generation)
	foldedCommitted := false
	defer func() {
		if foldedCommitted {
			foldAck(folded)
		} else {
			foldNack(folded, err)
		}
		if len(o.foldPending) > 0 {
			p := o.foldPending[0].event
			o.localDrive(events.EventReminderName(reminderPrefixNewEvent, p), time.Now())
		}
	}()

	rs := o.rstate
	newEvents := state.Inbox
	if len(folded) > 0 {
		newEvents = make([]*backend.HistoryEvent, 0, len(state.Inbox)+len(folded))
		newEvents = append(newEvents, state.Inbox...)
		for _, f := range folded {
			newEvents = append(newEvents, f.event)
		}
	}
	newEvents = unscheduledLast(state.History, newEvents)
	wi := &backend.WorkflowWorkItem{
		InstanceID: api.InstanceID(rs.GetInstanceId()),
		NewEvents:  newEvents,
		RetryCount: -1, // TODO
		State:      rs,
		Properties: make(map[string]any, 3),
	}

	wi.IncomingHistory = state.IncomingHistory

	started := o.getExecutionStartedEvent(state)
	workflowName := started.GetName()
	wi.Properties[todo.TurnPriorityProperty] = o.turnPriority(started)
	if done, committed, perr := o.guardPayloadSize(ctx, state, rs, folded, workflowName); done {
		foldedCommitted = committed
		return todo.RunCompletedFalse, perr
	}
	// Executing workflow code is a one-way operation. We must wait for the app code to report its completion, which
	// will trigger this callback channel.
	callback := make(chan bool, 1)
	wi.Properties[todo.CallbackChannelProperty] = callback
	// The backend answers the worker's completion call once this is settled:
	// nil as soon as a save commits the turn, including a stall or a save
	// followed by an error, and the turn's error on any other return.
	durable := todo.NewDurable()
	wi.Properties[todo.DurableProperty] = durable
	defer func() { durable.Settle(cmp.Or(err, errTurnNotSaved)) }()
	// A turn that returns before its save commits is retried, so it is recorded
	// as recoverable. The terminal status is set only once the save commits.
	diagnoseStatus := diag.StatusRecoverable
	if rs != nil && runtimestate.IsCompleted(rs) {
		// If workflow is already completed, set executionStatus to empty string
		// which will skip recording metrics for this execution.
		diagnoseStatus = ""
	}
	// Request to execute workflow
	log.Debugf("Workflow actor '%s': scheduling workflow execution with instanceId '%s'", o.actorID, wi.InstanceID)
	// Schedule the workflow execution by signaling the backend.
	// The engine shares wi.State with o.rstate (same pointer) and may
	// overwrite it during ContinueAsNew (*s = *newState in the applier). The
	// failure paths below therefore invalidate the cached state instead of
	// restoring a snapshot: they all return recoverable errors, so the
	// refired reminder reloads durable truth from the store. This avoids
	// deep-cloning the entire history on every turn for a rollback that
	// almost never happens.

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
		// wi.State pointer before the context was cancelled. Drop the cache
		// so the retry reloads from the store.
		o.invalidateCachedState()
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
				// The newest generation the worker's results produced is
				// saved by this, so the worker is told they were.
				if err = o.signAndSaveTurn(ctx, state, durable); err != nil {
					// signAndSaveTurn already invalidated the cache.
					return todo.RunCompletedFalse, err
				}
				// The CAN save persisted the effect of every consumed event,
				// including folded completions: their senders are acked.
				foldedCommitted = true

				// The generation bumped: void the escalation marks rather
				// than reap them (see reapEscalatedCompletions).
				o.reapEscalatedCompletions(state)

				// The save above committed the consumed ExecutionStarted:
				// elide the start backstop as on the normal commit path.
				if esHistoryEvent != nil && o.fastPath {
					o.deleteStartReminder(esHistoryEvent)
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
				// Non-CAN abandon: the engine may have mutated the shared
				// rstate. Drop the cache so the retry reloads from the store.
				o.invalidateCachedState()
			}
			return todo.RunCompletedFalse, wferrors.NewRecoverable(todo.ErrExecutionAborted)
		}
	}
	rs = wi.State

	// The engine has mutated the shared runtime state through wi.State. From
	// here until a save settles cache consistency (signAndSaveState re-primes
	// the cache on success and invalidates it on failure), every exit must drop
	// the cache.
	cacheSettled := false
	defer func() {
		if !cacheSettled {
			o.invalidateCachedState()
		}
	}()

	if err = o.handleStalled(ctx, state, rs, durable); err != nil {
		return todo.RunCompletedFalse, err
	}
	compactPatches(rs)
	early := o.stripUnmatchedResolutions(state, rs)

	// Reject a turn whose response provably came from a stale or duplicate
	// completion delivery  BEFORE any side effect.
	// The rejection is recoverable, so the driving reminder or wake retries the
	// turn; the retry re-registers its rendezvous, drains any displaced parked
	// response, and converges on the real one. ContinueAsNew turns are exempt:
	// the generation's history was replaced and IDs restart.
	if !rs.GetContinuedAsNew() {
		if kind, id, stale := staleTurnDuplicate(state, rs); stale {
			log.Warnf("Workflow actor '%s': rejecting turn whose response re-creates committed %s operation '%d' (stale completion delivery adopted across turns); retrying the turn", o.actorID, kind, id)
			diag.DefaultWorkflowMonitoring.WorkflowLocalWake(ctx, diag.StatusStaleTurnRejected)
			o.invalidateCachedState()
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
		o.pinGenerationExecutionID(state, rs)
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
			return todo.RunCompletedFalse, wferrors.NewRecoverable(err)
		}

		if err = o.createTimers(ctx, rs.GetPendingTimers(), state.Generation, o.getExecutionStartedEvent(state).GetName()); err != nil {
			return todo.RunCompletedFalse, wferrors.NewRecoverable(err)
		}
	}

	pendingTasks := rs.GetPendingTasks()

	createWorkflows, oerr := o.classifyOutboundMessages(rs)
	if oerr != nil {
		return todo.RunCompletedTrue, oerr
	}
	for _, msg := range createWorkflows {
		// A detached workflow has no parent and inherits nothing.
		if es := msg.GetHistoryEvent().GetExecutionStarted(); es.GetParentInstance() != nil {
			es.Priority = o.childStartPriority(rs.GetStartEvent())
		}
	}

	if err = o.signOutgoingHistories(wi, createWorkflows); err != nil {
		return todo.RunCompletedFalse, err
	}

	// Dispatch activities and messages, collecting failures. Activity
	// dispatches certify the reminder elision only when the janitor backstop
	// is provably armed first (durability before the ack, mirroring
	// driveNewEvent); on janitor failure the dispatch degrades to the durable
	// run-activity reminder path.
	elideActivityReminder := o.fastPath && len(pendingTasks) > 0
	if elideActivityReminder {
		if jerr := o.ensureJanitor(ctx, state); jerr != nil {
			log.Warnf("Workflow actor '%s': failed to ensure janitor reminder, dispatching activities with durable reminders: %v", o.actorID, jerr)
			elideActivityReminder = false
		}
	}
	activityResult := o.callActivities(ctx, pendingTasks, state, rs, wi.OutgoingHistory, elideActivityReminder)
	createResult := o.messages.CallCreateWorkflowStateMessage(ctx, createWorkflows, rs.GetNewEvents())

	dispatchErr := errors.Join(activityResult.Err, createResult.Err)
	if dispatchErr != nil {
		if errors.Is(dispatchErr, errPayloadSizeExceeded) {
			return todo.RunCompletedFalse, o.stallWorkflow(ctx, state, rs, durable,
				protos.StalledReason_PAYLOAD_SIZE_EXCEEDED, dispatchErr.Error())
		}
		if len(state.History) == 0 && (hasRemoteTasks(pendingTasks) || hasRemoteMessages(createWorkflows)) {
			cacheSettled = true
			return todo.RunCompletedFalse, o.savePartialDispatch(ctx, state, rs, durable, activityResult, createResult, dispatchErr)
		}

		return todo.RunCompletedFalse, wferrors.NewRecoverable(dispatchErr)
	}

	// A fastpath terminal turn may be driven by a local wake with no reminder
	// to nack, so the janitor is the durable driver for anything the turn
	// owes after the save: the parent notification, retention, the cascade.
	if o.fastPath && runtimestate.IsCompleted(rs) {
		if err = o.ensureJanitor(ctx, state); err != nil {
			return todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("failed to assert the janitor before the terminal save: %w", err))
		}
	}
	state.ApplyRuntimeStateChanges(rs)
	state.ClearInbox()
	for _, e := range early {
		state.AddToInbox(e)
	}
	if !wasCompleted && runtimestate.IsCompleted(rs) && o.getExecutionStartedEvent(state).GetParentInstance() != nil {
		state.SetParentNotifyPending(true)
	}

	if err = holdOrFailTurnSaveForTest(ctx); err != nil {
		return todo.RunCompletedFalse, err
	}
	err = o.signAndSaveTurn(ctx, state, durable)
	cacheSettled = true
	if err != nil {
		return todo.RunCompletedFalse, err
	}
	// The turn's single Multi is durable: folded completions are now in
	// history and their senders are acked (see the deferred fold handling).
	foldedCommitted = true

	o.reapEscalatedCompletions(state)

	// This turn consumed the ExecutionStarted event and its commit is
	// durable: the start backstop can only fire as a no-op, so elide it.
	if esHistoryEvent != nil && o.fastPath {
		o.deleteStartReminder(esHistoryEvent)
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
		} else if o.fastPath || o.janitorAsserted.Load() {
			// The repeating janitor does not self-clean on ack like the
			// one-shot reminders; remove it explicitly. janitorAsserted is
			// per-activation, so a janitor armed by a previous activation
			// would otherwise be skipped here; under the gate the delete is
			// attempted regardless (NotFound tolerated). Best-effort: a
			// missed delete self-deletes on its next fire against the
			// terminal state, and purge sweeps it on any binary version.
			o.deleteJanitor(ctx)
		}
		return todo.RunCompletedTrue, nil
	}

	return todo.RunCompletedFalse, nil
}

// classifyOutboundMessages returns the child creations to dispatch. Parent
// completions and cascade terminates belong to the terminal path, which
// rebuilds them from committed history.
func (o *orchestrator) classifyOutboundMessages(rs *backend.WorkflowRuntimeState) ([]*backend.WorkflowRuntimeStateMessage, error) {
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
			return nil, fmt.Errorf("workflow actor '%s': don't know how to process outbound message '%v'", o.actorID, msg)
		}
	}
	return createWorkflows, nil
}

// signOutgoingHistories signs this app's chunk of every outbound propagated
// history: activity dispatches keyed by action ID, and child creations.
// Lineage chunks from upstream apps are forwarded verbatim.
func (o *orchestrator) signOutgoingHistories(wi *backend.WorkflowWorkItem, createWorkflows []*backend.WorkflowRuntimeStateMessage) error {
	for _, ph := range wi.OutgoingHistory {
		if err := o.signing.SignOutgoingPropagatedHistory(ph, o.appID); err != nil {
			return err
		}
	}
	for _, msg := range createWorkflows {
		if err := o.signing.SignOutgoingPropagatedHistory(msg.GetPropagatedHistory(), o.appID); err != nil {
			return err
		}
	}
	return nil
}

// injectTimerReminderEvent feeds a fired durable timer into the inbox, or
// acks a firing of a timer the history is not waiting on (see
// judgeTimerFiring). fresh reports whether state was loaded by this call.
// Reports whether the caller must return, and with what.
func (o *orchestrator) injectTimerReminderEvent(ctx context.Context, reminder *actorapi.Reminder, state *wfenginestate.State, fresh bool) (bool, todo.RunCompleted, error) {
	if !strings.HasPrefix(reminder.Name, "timer-") || runtimestate.IsCompleted(o.rstate) {
		return false, todo.RunCompletedFalse, nil
	}
	var durableTimer backend.DurableTimer
	if err := reminder.Data.UnmarshalTo(&durableTimer); err != nil {
		// Likely the result of an incompatible durable task timer format change.
		// This is non-recoverable.
		return true, todo.RunCompletedTrue, err
	}

	if durableTimer.GetGeneration() < state.Generation {
		log.Infof("Workflow actor '%s': ignoring durable timer from previous generation '%v'", o.actorID, durableTimer.GetGeneration())
		return true, todo.RunCompletedFalse, nil
	}

	timerEvent := durableTimer.GetTimerEvent()
	// Validate the timer event is actually a TimerFired event. A crafted
	// reminder could contain arbitrary event types to inject into the inbox.
	if timerEvent.GetTimerFired() == nil {
		return true, todo.RunCompletedTrue, fmt.Errorf("workflow actor '%s': timer reminder contains non-TimerFired event type %T", o.actorID, timerEvent.GetEventType())
	}
	timerID := timerEvent.GetTimerFired().GetTimerId()
	verdict, created, reason := judgeTimerFiring(state.History, timerEvent.GetTimerFired())
	if gen := durableTimer.GetGeneration(); gen > state.Generation {
		// Armed by a continue-as-new turn whose save history does not show:
		// the history judged above is another generation's.
		verdict, created, reason = timerFiringNotCreated, nil, fmt.Sprintf("it is from generation %d, but the workflow is at generation %d", gen, state.Generation)
	}
	if verdict == timerFiringMatches {
		// timer fired event is precreated at the moment of creating the timer
		// set the timestamp to now so it is accurately recorded in the history
		timerEvent.Timestamp = timestamppb.Now()
		state.Inbox = append(state.Inbox, timerEvent)
		return false, todo.RunCompletedFalse, nil
	}

	// A turn arms its timers before it saves, so the firing can arrive while
	// the save that records its TimerCreated is still in flight, possibly on
	// the host that lost the actor to this one. Refuse it, as an activity
	// result ahead of its TaskScheduled is refused: the timer reminder
	// retries, and each retry reads the store again. The pending TimerFired
	// is stamped when the turn armed it. Past the window the save is fenced
	// before the firing is dropped, below.
	if verdict == timerFiringNotCreated && common.InSchedulingDurableWindow(timerEvent.GetTimestamp().AsTime()) {
		o.invalidateCachedState()
		return true, todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("firing of timer %d from reminder '%s': %s: %w", timerID, reminder.Name, reason, common.ErrSchedulingNotDurable))
	}

	// Judge a drop on the stored history: a cache that trails a peer's save
	// may not hold the TimerCreated yet.
	if !fresh {
		if err := o.confirmCachedState(ctx, state); err != nil {
			if errors.Is(err, api.ErrInstanceNotFound) {
				return true, todo.RunCompletedTrue, nil
			}
			return true, todo.RunCompletedFalse, err
		}
	}
	switch verdict {
	case timerFiringOtherFireTime:
		if err := o.rearmTimer(ctx, state, timerID, created); err != nil {
			return true, todo.RunCompletedFalse, wferrors.NewRecoverable(err)
		}
	case timerFiringNotCreated:
		// Past the window the arming turn's save can still be in flight: the
		// turn stamps the firing before it creates reminders and dispatches
		// work, and only then starts its save. Acking would delete the only
		// reminder a save that lands later records a TimerCreated for.
		if err := o.fenceInFlightSave(ctx, state); err != nil {
			return true, todo.RunCompletedFalse, err
		}
	}
	log.Infof("Workflow actor '%s': dropping the firing of timer %d from reminder '%s': %s", o.actorID, timerID, reminder.Name, reason)
	return true, todo.RunCompletedFalse, nil
}

// injectCascadeTerminateEvent feeds a reminder-delivered recursive terminate
// into the inbox. An already terminal workflow skips it.
func (o *orchestrator) injectCascadeTerminateEvent(reminder *actorapi.Reminder, state *wfenginestate.State) (bool, todo.RunCompleted, error) {
	if reminder.Name != reminderCascadeTerminate || runtimestate.IsCompleted(o.rstate) {
		return false, todo.RunCompletedFalse, nil
	}
	var cascadeEvent backend.HistoryEvent
	if err := reminder.Data.UnmarshalTo(&cascadeEvent); err != nil {
		return true, todo.RunCompletedTrue, err
	}
	// Validate the event type. A crafted reminder could contain arbitrary
	// event types to inject into the inbox.
	if cascadeEvent.GetExecutionTerminated() == nil {
		return true, todo.RunCompletedTrue, fmt.Errorf("workflow actor '%s': cascade-terminate reminder contains non-ExecutionTerminated event type %T", o.actorID, cascadeEvent.GetEventType())
	}
	// Only a child workflow is terminated by its parent, and this reminder
	// only comes from a parent on this app. An instance recorded as a child in
	// another workflow's history without being one (a rerun copies child IDs
	// its caller chose) is left alone.
	if parent := o.getExecutionStartedEvent(state).GetParentInstance(); parent == nil || cmp.Or(parent.GetAppID(), o.appID) != o.appID {
		log.Warnf("Workflow actor '%s': dropping cascade-terminate reminder: not a child workflow of this app", o.actorID)
		return true, todo.RunCompletedTrue, nil
	}
	cascadeEvent.Timestamp = timestamppb.Now()
	state.Inbox = append(state.Inbox, &cascadeEvent)
	return false, todo.RunCompletedFalse, nil
}

// handleEmptyInbox covers a fire with nothing to process: reload in case the
// cache trails a peer, then settle a terminal instance and ack. Returns the
// possibly reloaded state.
func (o *orchestrator) handleEmptyInbox(ctx context.Context, reminder *actorapi.Reminder, state *wfenginestate.State, fresh bool) (*wfenginestate.State, bool, todo.RunCompleted, error) {
	if len(state.Inbox) == 0 && len(o.foldPending) == 0 {
		// The in-memory cache may be stale: during a placement cluster failure
		// daprds will roll over the actor, so a peer host may have written a new
		// inbox event to the store since our cache was last updated. Drop the
		// cache and reload from the store before declaring this a no-op. Acking
		// SUCCESS off a stale empty inbox would tell the scheduler to delete the
		// job and strand the workflow on the durable event that's actually sitting
		// in the store. A terminal cached rstate is reloaded too: on
		// instance-ID reuse the store may already hold the new generation's
		// pending start, and acking off the stale cache would delete its
		// reminder.
		// The reload reads every history row, and a fan-out leaves about one
		// already-drained wake-up per activity, so it runs only when the
		// cache cannot be shown current: a state this turn loaded is, and so
		// is a cached running one the store's metadata row agrees with. A
		// terminal cache always reloads: settling it reads what the row does
		// not cover (the parent-notify row a peer may have set, and the
		// completion time of an instance recreated after a purge restarted
		// its generation).
		current := fresh
		if !current && !runtimestate.IsCompleted(o.rstate) {
			var cerr error
			if current, cerr = o.cachedInboxCurrent(ctx, state); cerr != nil {
				return state, true, todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("failed to confirm the cached state on empty-inbox path: %w", cerr))
			}
		}
		if !current {
			o.invalidateCachedState()
			var lerr error
			state, _, lerr = o.loadInternalState(ctx)
			if lerr != nil {
				return state, true, todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("failed to reload state on empty-inbox path: %w", lerr))
			}
			if state == nil {
				log.Warnf("No workflow state found for actor '%s' after reload, terminating execution", o.actorID)
				return state, true, todo.RunCompletedTrue, nil
			}
		}
	}

	if len(state.Inbox) == 0 && len(o.foldPending) == 0 {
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
			owed := state.ParentNotifyPending || state.OrderingDoneOwed()
			// A failure nacks the driving reminder; any driver other than the
			// dedicated retry reminder also arms it.
			if serr := o.settleTerminal(ctx, state, rst, reminder.Name != reminderNameParentNotify); serr != nil {
				return state, true, todo.RunCompletedFalse, serr
			}
			// A terminal cache always reloads above, so this state was read
			// whole this turn. A re-sent notification saved, and the refreshed
			// ETag may be a peer's: leave that to the next wake-up's reload.
			// The first row is cloned so the record does not pin the load's
			// buffers.
			if etag := state.MetadataETag(); !owed && etag != nil && len(state.RawHistory) > 0 {
				o.settled = &settledTerminal{
					etag:          *etag,
					generation:    state.Generation,
					historyLength: uint64(len(state.History)),
					firstRow:      bytes.Clone(state.RawHistory[0]),
				}
			}
		}
		log.Debugf(logEmptyInboxAck, o.actorID, reminder.Name)
		if o.fastPath && !completed {
			// Returning RunCompletedTrue deactivates the actor, and a
			// concurrent fold submit can append a held completion the moment
			// this no-op fire releases the lock: the deactivation would then
			// flush it into a sender retry (a spurious nack and a retry-long
			// stall). Keep the running actor resident; the actor runtime's
			// idle deactivation still bounds its lifetime.
			return state, true, todo.RunCompletedFalse, nil
		}
		return state, true, todo.RunCompletedTrue, nil
	}
	return state, false, todo.RunCompletedFalse, nil
}

// classifyStartability rejects a turn whose cached view disagrees with the
// durable one about the start event. Returns the possibly reloaded state.
func (o *orchestrator) classifyStartability(ctx context.Context, state *wfenginestate.State, esHistoryEvent *backend.HistoryEvent) (*wfenginestate.State, bool, todo.RunCompleted, error) {
	// A terminal rstate with a pending ExecutionStarted (or empty history)
	// means the cache trails a purge/recreate; running the turn would
	// resurrect the instance as PENDING with no name. Reload and retry.
	if runtimestate.IsCompleted(o.rstate) && (esHistoryEvent != nil || len(state.History) == 0) {
		log.Warnf("Workflow actor '%s': cached runtime state is terminal but the durable view holds a pending start (history len %d); reloading before running", o.actorID, len(state.History))
		o.invalidateCachedState()
		return state, true, todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("workflow actor '%s': inconsistent cached state (terminal runtime state with pending start), reloaded", o.actorID))
	}

	// Events but no ExecutionStarted anywhere: the committed start was lost
	// and the instance would report PENDING forever while its work is
	// silently dropped. Reclassify against durable truth first (the cache
	// may trail a peer host's committed start), then fail terminally.
	if esHistoryEvent == nil && len(state.History) == 0 {
		o.invalidateCachedState()
		var lerr error
		state, _, lerr = o.loadInternalState(ctx)
		if lerr != nil {
			return state, true, todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("failed to reload state to classify unstartable inbox: %w", lerr))
		}
		if state == nil {
			log.Warnf("No workflow state found for actor '%s' after reload, terminating execution", o.actorID)
			return state, true, todo.RunCompletedTrue, nil
		}
		if isUnstartableState(state) {
			c, ferr := o.failUnstartableWorkflow(ctx, state)
			return state, true, c, ferr
		}
		// Startable after all: retry against the reloaded view.
		return state, true, todo.RunCompletedFalse, wferrors.NewRecoverable(fmt.Errorf("workflow actor '%s': cached state held events with no ExecutionStarted but the durable state is startable; reloaded", o.actorID))
	}
	return state, false, todo.RunCompletedFalse, nil
}

// savePartialDispatch commits a first turn whose remote dispatches partly
// failed: dispatched events stay in history, failed ones are withheld, and
// the inbox is kept so the existing reminder retries. The caller owns the
// cache-settled and diagnostic bookkeeping its deferred closures read. The
// turn is saved, so turn is settled as saved although an error is returned.
func (o *orchestrator) savePartialDispatch(ctx context.Context, state *wfenginestate.State, rs *backend.WorkflowRuntimeState, turn *todo.Durable, activityResult, createResult messages.DispatchResult, dispatchErr error) error {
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
	origNewEvents := rs.GetNewEvents()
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
	if saveErr := o.signAndSaveTurn(ctx, state, turn); saveErr != nil {
		return saveErr
	}
	o.reapEscalatedCompletions(state)
	return wferrors.NewRecoverable(dispatchErr)
}

// guardPayloadSize stalls a turn whose merged payload exceeds the limit,
// persisting taken completions first so the stall stays recoverable. The
// second return says whether they were committed, which the caller's
// deferred ack or nack depends on.
func (o *orchestrator) guardPayloadSize(ctx context.Context, state *wfenginestate.State, rs *backend.WorkflowRuntimeState, folded []*foldEntry, workflowName string) (bool, bool, error) {
	reason, description, oversize := o.workflowPayloadOversize(ctx, state, foldedEvents(folded), workflowName)
	if !oversize {
		return false, false, nil
	}
	var committed bool
	// Persist taken completions into the durable inbox before stalling:
	// a nacked fold dies with its sender's process, leaving the stall
	// unrecoverable once a restart lifts the limit (the janitor skips
	// stalled instances and the durable run-activity reminder was
	// elided). The inbox write is a state-store Multi, not an app call,
	// so the body limit does not apply; the janitor's pending-inbox arm
	// re-runs this turn each period and proceeds once the limit allows.
	if len(folded) > 0 {
		for _, f := range folded {
			state.AddToInbox(f.event)
		}
		if serr := o.signAndSaveState(ctx, state); serr != nil {
			return true, false, serr
		}
		if jerr := o.ensureJanitor(ctx, state); jerr != nil {
			return true, false, jerr
		}
		committed = true
	}
	return true, committed, o.stallWorkflow(ctx, state, rs, nil, reason, description)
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
// fire, the janitor) leaves the same state behind: the pending parent
// notification, the ordering key's release, the retention reminder and the
// recursive terminate. rst is read before the re-send, whose save may drop
// the cached runtime state.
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
	if err = o.handleRetention(ctx, state, status, completedAt); err != nil {
		return wferrors.NewRecoverable(fmt.Errorf("failed to (re)create the retention reminder: %w", err))
	}
	if err = o.terminateChildren(ctx, state); err != nil {
		return wferrors.NewRecoverable(fmt.Errorf("failed to (re)deliver the recursive terminate to children: %w", err))
	}
	// Before the parent: an unreachable parent must not hold the key.
	if err = o.ordering.Deliver(ctx, state, arm); err != nil {
		return err
	}
	if state.ParentNotifyPending {
		return o.resendParentNotification(ctx, state, arm)
	}
	return nil
}

func (o *orchestrator) handleRetention(ctx context.Context, state *wfenginestate.State, status protos.OrchestrationStatus, completedAt time.Time) error {
	if o.retentionPolicy == nil {
		return nil
	}

	started := o.getExecutionStartedEvent(state)
	name := started.GetName()
	entry := o.retentionPolicy.Workflow(name)
	var dueTime *time.Duration
	if entry == nil || !entry.RetainForever {
		dueTime = retentionTTL(entry.Policy(), status)
		if dueTime == nil {
			dueTime = retentionTTL(o.retentionPolicy, status)
		}
	}
	if dueTime == nil {
		// Only a reused ID (Reset bumps the generation) can hold a previous
		// run's reminder, which would purge this run at that run's deadline.
		// A failed delete is returned so the settle is retried: the reminder
		// left behind would otherwise fire for this run.
		if state.Generation > 1 {
			err := o.reminders.Delete(ctx, &actorapi.DeleteReminderRequest{
				Name:      retentionReminderName,
				ActorType: o.retentionActorType,
				ActorID:   o.actorID,
			})
			if grpcstatus.Code(err) != codes.NotFound {
				return err
			}
		}
		return nil
	}

	log.Debugf("Workflow actor '%s': setting retention reminder for workflow '%s' with status '%s' and due time '%v'", o.actorID, name, status.String(), *dueTime)
	_, err := o.createRetentionReminder(ctx, retentionReminderName, started.GetWorkflowInstance().GetExecutionId().GetValue(), completedAt.Add(*dueTime))
	return err
}

// retentionTTL returns the policy's TTL for a terminal status: the
// status-specific value if set, otherwise anyTerminal. Nil if neither is set.
func retentionTTL(p *config.WorkflowStateRetentionPolicy, status protos.OrchestrationStatus) *time.Duration {
	if p == nil {
		return nil
	}
	switch {
	case p.Completed != nil && status == protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED:
		return p.Completed
	case p.Terminated != nil && status == protos.OrchestrationStatus_ORCHESTRATION_STATUS_TERMINATED:
		return p.Terminated
	case p.Failed != nil && status == protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED:
		return p.Failed
	}
	return p.AnyTerminal
}

// staleTurnDuplicate reports whether rs.NewEvents re-creates an operation
// (task, timer, or child workflow) whose creation event already exists in the
// committed history with the same event ID.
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

// stripUnmatchedResolutions removes from rs.NewEvents any resolution that
// resolves nothing: an activity result, timer firing or child workflow result
// with no matching TaskScheduled, TimerCreated or ChildWorkflowInstanceCreated
// in persisted history or among this execution's new events. The app-side
// SDK ignores such events, so without this they would be persisted into
// history with no effect, where they poison dedup for a later operation that
// legitimately reuses the same event ID.
//
// It returns early: the removed activity and child workflow results that may
// still be consumed, to be kept in the inbox for a later turn. A turn dispatches its activities,
// creates its timers and starts its child workflows before it saves, so when
// that save fails a resolution can arrive before the event that schedules it
// is saved, and the workflow may schedule the step again only in a later
// turn. A resolution is dropped instead once it can never be consumed: the
// workflow completed or continued as new, or this generation has already
// passed the event ID it resolves, the rule admission applies (activityDrop).
// A straggler from a previous generation is dropped at admission by the
// execution ID it carries back.
func (o *orchestrator) stripUnmatchedResolutions(state *wfenginestate.State, rs *backend.WorkflowRuntimeState) (early []*backend.HistoryEvent) {
	scheduled := make(map[scheduling]struct{})
	index := func(events []*backend.HistoryEvent) {
		for _, e := range events {
			if k, ok := schedules(e); ok {
				scheduled[k] = struct{}{}
			}
		}
	}
	index(state.History)
	index(rs.GetNewEvents())

	matched := func(e *backend.HistoryEvent) bool {
		k, ok := resolves(e)
		if !ok {
			return true
		}
		_, found := scheduled[k]
		return found
	}

	events := rs.GetNewEvents()
	if !slices.ContainsFunc(events, func(e *backend.HistoryEvent) bool { return !matched(e) }) {
		return nil
	}
	keep := !runtimestate.IsCompleted(rs) && !rs.GetContinuedAsNew()
	// Rebuild into a fresh backing array so callers holding the original
	// slice are unaffected.
	filtered := make([]*backend.HistoryEvent, 0, len(events)-1)
	for _, ev := range events {
		if matched(ev) {
			filtered = append(filtered, ev)
			continue
		}
		k, _ := resolves(ev)
		if ev.GetTimerFired() != nil {
			// A timer reminder's firing reaches a turn only when history
			// holds its TimerCreated (injectTimerReminderEvent), and daprd
			// saves no inbox row for a firing, so one unmatched here came
			// from elsewhere, such as an inbox row another writer saved. It
			// has no row worth keeping: a timer's durable home is its
			// reminder.
			log.Warnf("Workflow actor '%s': dropping the firing of timer %d from the inbox, which the workflow has not created", o.actorID, k.id)
			continue
		}
		if keep && !passedID(state.History, k.id) && !passedID(events, k.id) {
			log.Warnf("Workflow actor '%s': keeping the resolution of %s %d in the inbox until the workflow schedules it", o.actorID, k.kind, k.id)
			early = append(early, ev)
			continue
		}
		log.Warnf("Workflow actor '%s': discarding resolution event %T that matches no operation scheduled in persisted history or in this execution (stale event from a previous generation?)", o.actorID, ev.GetEventType())
	}
	rs.NewEvents = filtered
	return early
}

// unscheduledLast returns events with the resolutions whose step history has
// not scheduled moved to the end, keeping the order within each group. A
// worker replays new events in order, and a worker that does not buffer an
// early resolution ignores one whose step does not exist yet; handed after
// the events that lead the workflow to schedule the step, it resolves the
// step in the same turn.
func unscheduledLast(history, events []*backend.HistoryEvent) []*backend.HistoryEvent {
	var scheduled map[scheduling]struct{}
	unscheduled := func(e *backend.HistoryEvent) bool {
		k, ok := resolves(e)
		if !ok {
			return false
		}
		if scheduled == nil {
			scheduled = make(map[scheduling]struct{})
			for _, h := range history {
				if hk, isScheduling := schedules(h); isScheduling {
					scheduled[hk] = struct{}{}
				}
			}
		}
		_, found := scheduled[k]
		return !found
	}
	i := slices.IndexFunc(events, unscheduled)
	if i < 0 {
		return events
	}
	out := make([]*backend.HistoryEvent, 0, len(events))
	out = append(out, events[:i]...)
	var last []*backend.HistoryEvent
	for _, e := range events[i:] {
		if unscheduled(e) {
			last = append(last, e)
			continue
		}
		out = append(out, e)
	}
	return append(out, last...)
}

// onlyUnscheduled reports whether every event in events is a resolution whose
// step history has not scheduled. A turn only keeps such events in the inbox
// again, so an inbox holding nothing else gives a turn nothing to consume.
func onlyUnscheduled(history, events []*backend.HistoryEvent) bool {
	for _, e := range events {
		k, ok := resolves(e)
		if !ok || slices.ContainsFunc(history, func(h *backend.HistoryEvent) bool {
			hk, isScheduling := schedules(h)
			return isScheduling && hk == k
		}) {
			return false
		}
	}
	return true
}

// resolutionsAfterScheduling returns history with each activity result,
// timer firing or child workflow result that precedes the event scheduling
// its step moved to just after that event. A worker that does not buffer an
// early resolution ignores one replayed before the workflow has scheduled
// the step, so a history persisted in that shape (release 1.17 could persist
// a completion ahead of the event that led the workflow to schedule the
// step) would never resolve it. Only the replayed view is reordered; the
// persisted rows are untouched. A resolution of a step the history never
// schedules stays where it is. The slice is returned as is when nothing has
// to move.
func resolutionsAfterScheduling(history []*backend.HistoryEvent) []*backend.HistoryEvent {
	var at map[scheduling]int
	var out []*backend.HistoryEvent
	var moved map[int][]*backend.HistoryEvent
	for i, e := range history {
		if k, ok := resolves(e); ok {
			if at == nil {
				at = make(map[scheduling]int)
				for j, h := range history {
					if sk, isScheduling := schedules(h); isScheduling {
						at[sk] = j
					}
				}
			}
			if j, found := at[k]; found && j > i {
				if out == nil {
					out = append(make([]*backend.HistoryEvent, 0, len(history)), history[:i]...)
					moved = make(map[int][]*backend.HistoryEvent)
				}
				moved[j] = append(moved[j], e)
				continue
			}
		}
		if out != nil {
			out = append(append(out, e), moved[i]...)
		}
	}
	if out == nil {
		return history
	}
	return out
}

// scheduling names a step of a workflow by its kind and the event ID of the
// history event that scheduled it.
type scheduling struct {
	kind string
	id   int32
}

// schedules returns the step e schedules, if e is a TaskScheduled,
// TimerCreated or ChildWorkflowInstanceCreated.
func schedules(e *backend.HistoryEvent) (scheduling, bool) {
	switch {
	case e.GetTaskScheduled() != nil:
		return scheduling{"task", e.GetEventId()}, true
	case e.GetTimerCreated() != nil:
		return scheduling{"timer", e.GetEventId()}, true
	case e.GetChildWorkflowInstanceCreated() != nil:
		return scheduling{"child workflow", e.GetEventId()}, true
	}
	return scheduling{}, false
}

// resolves returns the step e resolves, if e is an activity result, a timer
// firing or a child workflow result.
func resolves(e *backend.HistoryEvent) (scheduling, bool) {
	switch {
	case e.GetTaskCompleted() != nil:
		return scheduling{"task", e.GetTaskCompleted().GetTaskScheduledId()}, true
	case e.GetTaskFailed() != nil:
		return scheduling{"task", e.GetTaskFailed().GetTaskScheduledId()}, true
	case e.GetTimerFired() != nil:
		return scheduling{"timer", e.GetTimerFired().GetTimerId()}, true
	case e.GetChildWorkflowInstanceCompleted() != nil:
		return scheduling{"child workflow", e.GetChildWorkflowInstanceCompleted().GetTaskScheduledId()}, true
	case e.GetChildWorkflowInstanceFailed() != nil:
		return scheduling{"child workflow", e.GetChildWorkflowInstanceFailed().GetTaskScheduledId()}, true
	}
	return scheduling{}, false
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
			// DetachedWorkflowInstanceCreated is intentionally NOT in the
			// allow-list above: it is only ever produced by the caller's own
			// applier and persisted into the caller's history directly, so it
			// should never appear in an inbox. If it does, treat it as
			// injected and drop it.
			log.Warnf("Dropping injected inbox event: unknown event type %T", et)
			continue
		}
		valid = append(valid, e)
	}

	return valid
}

// isUnstartableState reports whether the durable state can never progress:
// inbox events with an empty history and no pending ExecutionStarted. The
// shape only arises when the committed start was lost.
func isUnstartableState(state *wfenginestate.State) bool {
	return len(state.Inbox) > 0 && len(state.History) == 0 && pendingstart.Event(state) == nil
}

// failUnstartableWorkflow commits a FAILED completion describing the dropped
// inbox events, drains the inbox, and acks the driving reminder so
// redelivery stops.
func (o *orchestrator) failUnstartableWorkflow(ctx context.Context, state *wfenginestate.State) (todo.RunCompleted, error) {
	kinds := make([]string, 0, len(state.Inbox))
	for _, e := range state.Inbox {
		kinds = append(kinds, fmt.Sprintf("%T", e.GetEventType()))
	}
	msg := fmt.Sprintf("workflow instance holds %d inbox event(s) (%s) but an empty history and no pending ExecutionStarted; the committed start event was lost and the instance can never progress",
		len(state.Inbox), strings.Join(kinds, ", "))
	log.Errorf("Workflow actor '%s': %s; failing the workflow instance", o.actorID, msg)

	// RuntimeStatus reports PENDING whenever the start event is missing,
	// so a synthetic ExecutionStarted must precede the FAILED completion
	// for it to surface. The original start is lost; only the ID is known.
	state.AddToHistory(&backend.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionStarted{
			ExecutionStarted: &protos.ExecutionStartedEvent{
				WorkflowInstance: &protos.WorkflowInstance{
					InstanceId: o.actorID,
				},
			},
		},
	})
	state.AddToHistory(&backend.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionCompleted{
			ExecutionCompleted: &protos.ExecutionCompletedEvent{
				WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED,
				FailureDetails: &protos.TaskFailureDetails{
					ErrorType:    staterrors.ErrorTypeUnstartableState,
					ErrorMessage: msg,
				},
			},
		},
	})
	state.ClearInbox()
	if err := o.signAndSaveState(ctx, state); err != nil {
		return todo.RunCompletedFalse, err
	}
	diag.DefaultWorkflowMonitoring.WorkflowLocalWake(ctx, diag.StatusUnstartableFailed)
	if err := o.handleRetention(ctx, state, protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED, time.Now()); err != nil {
		return todo.RunCompletedFalse, wferrors.NewRecoverable(err)
	}
	return todo.RunCompletedTrue, nil
}

// pinGenerationExecutionID gives the generation the engine just started a
// deterministic execution ID. The engine mints a random one per execution of
// the turn, and a turn is at-least-once: it dispatches the new generation's
// child creations before it commits, so a commit that fails and a reminder
// that re-runs the turn mint a second ID for the same generation. The children
// then reject the retried create as a collision with another execution of the
// parent, and the parent fails the task. Derived from the previous
// generation's ID and the new generation number, the re-run mints the same ID,
// and the retry becomes the duplicate the create path already ignores. A purge
// and recreate starts a new chain, since its first generation carries a fresh
// ID.
func (o *orchestrator) pinGenerationExecutionID(state *wfenginestate.State, rs *backend.WorkflowRuntimeState) {
	seed := o.getExecutionStartedEvent(state).GetWorkflowInstance().GetExecutionId().GetValue()
	if seed == "" {
		seed = o.actorID
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, fmt.Appendf(nil, "%s/%d", seed, state.Generation)).String()
	for _, e := range rs.GetNewEvents() {
		if es := e.GetExecutionStarted(); es.GetWorkflowInstance() != nil {
			es.WorkflowInstance.ExecutionId = wrapperspb.String(id)
		}
	}
	for _, msg := range rs.GetPendingMessages() {
		if pi := msg.GetHistoryEvent().GetExecutionStarted().GetParentInstance(); pi.GetWorkflowInstance() != nil {
			pi.WorkflowInstance.ExecutionId = wrapperspb.String(id)
		}
	}
}
