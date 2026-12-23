/*
Copyright 2026 The Dapr Authors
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
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
)

// errOutboxEnded fails a delivery the event-notify reminder runs when the
// workflow is tombstoned, purged or replaced during it, so the reminder fires
// again if the cleanup that ended it fails and leaves the outbox behind.
var errOutboxEnded = errors.New("workflow ended during outbox delivery")

// outboxDeliveryTimeout bounds one SendEvent delivery to its target.
const outboxDeliveryTimeout = 5 * time.Second

// reminderNameEventNotify drives delivery of the outbox when the delivery
// after the turn's save did not run or did not finish: a crash after the
// save, or a target that failed. Its fire delivers the outbox and fails while
// events are still owed, so the scheduler retries it.
const reminderNameEventNotify = "event-notify"

// sendEventTimeout is how long a send may stay owed before a workflow that
// continues as new is terminated instead. It counts from the send, not from
// the ContinueAsNew. The env override is for tests, not a supported setting.
var sendEventTimeout = sync.OnceValue(func() time.Duration {
	return common.EnvDurationOr("DAPR_WORKFLOW_SEND_EVENT_TIMEOUT", time.Hour)
})

// kickOutbox starts a delivery of the outbox in the background. When one is
// already running for this instance, that one reads the outbox again once it
// is done. Delivery holds no turn lock while it calls the targets, so two
// workflows sending to each other, or a workflow sending to itself, cannot
// block on each other. Anything it fails to deliver stays in the outbox and
// the event-notify reminder retries it.
func (o *orchestrator) kickOutbox() {
	o.outboxKicked.Store(true)
	if !o.outboxBusy.CompareAndSwap(false, true) {
		return
	}
	if !o.detached.Go(o.runOutbox) {
		o.outboxBusy.Store(false)
	}
}

// runOutbox delivers the outbox while kicks arrive. outboxBusy is true for as
// long as it runs, so at most one runs per actor object.
func (o *orchestrator) runOutbox(ctx context.Context) {
	for {
		for o.outboxKicked.Swap(false) {
			if err := o.drainOutbox(ctx, false); err != nil {
				log.Debugf("Workflow actor '%s': outbox delivery incomplete, the event-notify reminder retries: %v", o.actorID, err)
				if rerr := o.assertEventNotifyReminder(time.Now()); rerr != nil {
					log.Warnf("Workflow actor '%s': failed to arm the event-notify reminder: %v", o.actorID, rerr)
				}
				o.outboxBusy.Store(false)
				return
			}
		}
		o.outboxBusy.Store(false)
		// A kick that came after the last Swap saw outboxBusy still true and
		// left the delivery to this goroutine.
		if !o.outboxKicked.Load() || !o.outboxBusy.CompareAndSwap(false, true) {
			return
		}
	}
}

// owesSends reports whether the actor should stay active for its outbox: a
// delivery is running, or the cached state, when there is one, still owes
// sent events. Deactivating would close the lock the delivery needs to record
// what it delivered; the event-notify reminder then delivers them again and
// the target drops the duplicates. Called under the turn lock.
func (o *orchestrator) owesSends() bool {
	return o.outboxBusy.Load() || (o.state != nil && o.state.HasOutbox())
}

// drainOutbox delivers every sent event in the outbox and removes those the
// target acknowledged or permanently rejected. It fails when an event it
// tried to deliver is still owed; events another turn added meanwhile are
// left to the delivery that turn's save starts. fromReminder says the
// event-notify reminder runs it. Otherwise it runs after a turn's save, and
// deletes that reminder once the outbox is empty, so the reminder fires only
// when a delivery did not finish.
func (o *orchestrator) drainOutbox(ctx context.Context, fromReminder bool) error {
	if err := o.enter("outbox"); err != nil {
		return err
	}
	defer o.wg.Done()

	// The snapshot reads ended under the turn lock, with the outbox it
	// copies: a tombstone, purge or replacement after it stops the loop. A
	// run of the event-notify reminder that stops fails, so the reminder is
	// not acked; a run after a save leaves that save's reminder in place.
	stop := func() error {
		if fromReminder {
			return errOutboxEnded
		}
		return nil
	}
	sent, ended, err := o.snapshotOutbox(ctx, fromReminder)
	if err != nil || len(sent) == 0 {
		return err
	}

	var done []*backend.HistoryEvent
	var owed error
	// A target that failed gets none of its later events in this pass, so
	// they reach it in the order they were sent.
	failed := make(map[string]struct{})
	for _, e := range sent {
		// Deactivate waits for this loop; stop so it waits for one delivery
		// at most. The rest stay owed and the event-notify reminder retries.
		if o.isRetired() {
			return targeterrors.NewClosed("outbox")
		}
		if o.ended.Load() != ended {
			return stop()
		}
		// An empty target app routes to this app, as an explicit one does.
		app := e.GetRouter().GetTargetAppID()
		if app == "" {
			app = o.appID
		}
		target := app + "/" + e.GetEventSent().GetInstanceId()
		if _, ok := failed[target]; ok {
			continue
		}
		if derr := o.deliverSent(ctx, e); derr != nil {
			log.Warnf("Workflow actor '%s': failed to deliver event '%s' to workflow '%s', will retry: %v", o.actorID, e.GetEventSent().GetName(), e.GetEventSent().GetInstanceId(), derr)
			owed = derr
			failed[target] = struct{}{}
			continue
		}
		done = append(done, e)
	}
	if len(done) == 0 {
		return owed
	}

	unlock, err := o.contextLockMeasured(ctx, "outbox")
	if err != nil {
		return err
	}
	defer unlock()
	// Turns and Deactivate wait on this lock: bound the store and scheduler
	// calls made under it. A timeout leaves the events owed.
	ctx, cancel := context.WithTimeout(ctx, detachedReminderTimeout)
	defer cancel()
	o.dropFallbackCache(ctx)
	state, _, err := o.loadInternalState(ctx)
	if err != nil || state == nil {
		return err
	}
	// A tombstone, purge or replacement during the last target call, or one
	// this load detected: the state is no longer the one the events came from.
	if o.ended.Load() != ended {
		return stop()
	}
	// A save whose metadata refresh fails drops the cache, o.rstate included.
	rstate := o.rstate
	state.RemoveFromOutbox(done)
	if state.OutboxDirty() {
		if err = o.signAndSaveState(ctx, state); err != nil {
			return err
		}
	}
	if state.HasOutbox() {
		return owed
	}
	if err = o.retainOnceDelivered(ctx, state, rstate); err != nil {
		return err
	}
	o.releaseCompleted(rstate)
	// A turn that adds sends arms the reminder under this lock, so an empty
	// outbox here owes nothing the reminder must drive.
	if !fromReminder {
		o.deleteReminderTolerant(ctx, &actorapi.DeleteReminderRequest{
			Name:      reminderNameEventNotify,
			ActorType: o.actorTypeBuilder.Workflow(o.appID),
			ActorID:   o.actorID,
		}, "event-notify reminder (it will fire and find the outbox empty)")
	}
	return owed
}

// snapshotOutbox copies the outbox under the turn lock, and returns ended as
// it stands for that copy, including a load the snapshot made. With fence, an
// empty outbox is saved back before the reminder is acked: the save moves the
// metadata row's ETag, so a turn save still in flight from a previous host
// fails instead of landing sends after the ack, and its turn is retried.
func (o *orchestrator) snapshotOutbox(ctx context.Context, fence bool) ([]*backend.HistoryEvent, uint64, error) {
	unlock, err := o.contextLockMeasured(ctx, "outbox")
	if err != nil {
		return nil, 0, err
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, detachedReminderTimeout)
	defer cancel()
	o.dropFallbackCache(ctx)
	// A cached empty outbox may be stale: another host may have saved sends
	// since. Reload, so the reminder is not acked off the stale cache.
	if o.state != nil && !o.state.HasOutbox() {
		o.invalidateCachedState()
	}
	state, _, err := o.loadInternalState(ctx)
	if err != nil || state == nil {
		return nil, 0, err
	}
	if fence && !state.HasOutbox() {
		rstate := o.rstate
		if err = o.signAndSaveState(ctx, state); err != nil {
			return nil, 0, fmt.Errorf("failed to save the empty outbox before acking the event-notify reminder: %w", err)
		}
		if err = o.retainOnceDelivered(ctx, state, rstate); err != nil {
			return nil, 0, err
		}
		o.releaseCompleted(rstate)
	}
	return append([]*backend.HistoryEvent(nil), state.Outbox()...), o.ended.Load(), nil
}

// releaseCompleted drops the cached state of a completed workflow whose
// outbox is now empty, as the turn that completes it does when it owes no
// sends: nothing else needs the history, and later calls reload it. Called
// under the turn lock.
func (o *orchestrator) releaseCompleted(rstate *backend.WorkflowRuntimeState) {
	if runtimestate.IsCompleted(rstate) {
		o.invalidateCachedState()
	}
}

// retainOnceDelivered arms retention again for a completed workflow whose
// outbox is now empty: a retention purge that fired while sent events were
// owed was refused.
func (o *orchestrator) retainOnceDelivered(ctx context.Context, state *wfenginestate.State, rstate *backend.WorkflowRuntimeState) error {
	if !runtimestate.IsCompleted(rstate) {
		return nil
	}
	completedAt, err := runtimestate.CompletedTime(rstate)
	if err != nil || completedAt.IsZero() {
		completedAt = time.Now()
	}
	if err = o.handleRetention(ctx, state, runtimestate.RuntimeStatus(rstate), completedAt); err != nil {
		return fmt.Errorf("failed to (re)create the retention reminder after delivering sent events: %w", err)
	}
	return nil
}

// deliverSent raises the sent event on its target. It carries the EventSent
// timestamp, so a re-delivery is recognised by the target as a duplicate.
func (o *orchestrator) deliverSent(ctx context.Context, e *backend.HistoryEvent) error {
	es := e.GetEventSent()
	raised := &backend.HistoryEvent{
		EventId:   -1,
		Timestamp: e.GetTimestamp(),
		EventType: &protos.HistoryEvent_EventRaised{
			EventRaised: &protos.EventRaisedEvent{Name: es.GetName(), Input: es.GetInput()},
		},
		Router: e.GetRouter(),
	}
	cctx, cancel := context.WithTimeout(ctx, outboxDeliveryTimeout)
	defer cancel()
	res := o.messages.CallAddEventStateMessage(cctx, []*backend.WorkflowRuntimeStateMessage{{
		HistoryEvent:     raised,
		TargetInstanceId: es.GetInstanceId(),
	}}, nil)
	if res.Err != nil {
		return fmt.Errorf("failed to raise event on workflow '%s': %w", es.GetInstanceId(), res.Err)
	}
	return nil
}

// holdContinueAsNew handles a turn that continues as new while sent events
// are still owed. ContinueAsNew replaces the history the outbox points into,
// so the turn is not saved and its reminder retries it. Once the oldest owed
// send is older than sendEventTimeout, a terminate event is saved to the inbox
// instead, so the retried turn terminates the workflow and does not continue
// as new. The owed sends stay in the outbox and are still delivered.
func (o *orchestrator) holdContinueAsNew(ctx context.Context, state *wfenginestate.State) error {
	o.kickOutbox()
	owed := state.Outbox()
	oldest := owed[0]
	if time.Since(oldest.GetTimestamp().AsTime()) < sendEventTimeout() {
		return wferrors.NewRecoverable(fmt.Errorf("continue-as-new waits for %d sent event(s) to be delivered", len(owed)))
	}
	es := oldest.GetEventSent()
	reason := fmt.Sprintf("event '%s' sent to workflow '%s' on app '%s' was not delivered within %s, so the workflow cannot continue as new",
		es.GetName(), es.GetInstanceId(), cmp.Or(oldest.GetRouter().GetTargetAppID(), o.appID), sendEventTimeout())
	log.Warnf("Workflow actor '%s': terminating: %s", o.actorID, reason)
	output, err := json.Marshal(reason)
	if err != nil {
		return err
	}
	state.AddToInbox(&backend.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionTerminated{
			ExecutionTerminated: &protos.ExecutionTerminatedEvent{Input: wrapperspb.String(string(output)), Recurse: true},
		},
	})
	if err = o.signAndSaveState(ctx, state); err != nil {
		return err
	}
	return wferrors.NewRecoverable(fmt.Errorf("workflow terminated: %s", reason))
}

// assertEventNotifyReminder arms the event-notify reminder to fire at due.
// The fixed name makes re-asserts idempotent. It runs on the actor's root
// context, as the delivery's own context may be done.
func (o *orchestrator) assertEventNotifyReminder(due time.Time) error {
	ctx, cancel := context.WithTimeout(o.rootCtx, detachedReminderTimeout)
	defer cancel()
	return o.createWorkflowReminderForever(ctx, reminderNameEventNotify, nil, due, o.appID, nil)
}

// armEventNotify arms the event-notify reminder before a save that records
// sent events, so a crash before the delivery after the save still delivers.
// Its due time leaves that delivery time to finish first.
func (o *orchestrator) armEventNotify(events []*backend.HistoryEvent) error {
	if !hasEventSent(events) {
		return nil
	}
	if err := o.assertEventNotifyReminder(time.Now().Add(outboxDeliveryTimeout)); err != nil {
		return wferrors.NewRecoverable(fmt.Errorf("failed to arm the event-notify reminder before saving sent events: %w", err))
	}
	return nil
}

func hasEventSent(events []*backend.HistoryEvent) bool {
	for _, e := range events {
		if e.GetEventSent() != nil {
			return true
		}
	}
	return false
}
