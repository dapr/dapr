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
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

func (o *orchestrator) createTimers(ctx context.Context, es []*backend.HistoryEvent, generation uint64, workflowName string) error {
	for _, e := range es {
		if err := o.createTimer(ctx, e, generation, workflowName); err != nil {
			return err
		}
	}

	return nil
}

// hasUnfiredTimers returns true if the runtime state contains TimerCreated
// events that do not have a corresponding TimerFired event.
func hasUnfiredTimers(rs *protos.WorkflowRuntimeState) bool {
	var created, fired int
	for _, events := range [2][]*protos.HistoryEvent{
		(rs.GetOldEvents()),
		(rs.GetNewEvents()),
	} {
		for _, e := range events {
			if e.GetTimerCreated() != nil {
				created++
			} else if e.GetTimerFired() != nil {
				fired++
			}
		}
	}
	return created > fired
}

// timerFiringVerdict is what history says of a timer reminder's firing.
type timerFiringVerdict int

const (
	// timerFiringMatches: the firing resolves a timer history is waiting on.
	timerFiringMatches timerFiringVerdict = iota
	// timerFiringAlreadyFired: history records the timer as fired, so the
	// firing is a redelivery.
	timerFiringAlreadyFired
	// timerFiringNotCreated: history holds no TimerCreated for the timer.
	// Either the turn that created it failed to save, or its save is still
	// in flight, on this host or another one.
	timerFiringNotCreated
	// timerFiringOtherFireTime: history's TimerCreated is due at another time
	// than the firing.
	timerFiringOtherFireTime
)

// judgeTimerFiring reports what history says of a timer reminder's firing
// tf, the timer's TimerCreated when the firing matches it or is due at
// another time, and a reason for the log when the firing does not match.
//
// A turn arms its timers before it saves, so when the save fails, the turn's
// timer reminders stay armed for timers history never records. The turn that
// runs again creates each timer afresh under the same ID, with a later fire
// time, and the earlier reminder's firing would complete the new timer early.
// Such a firing names no TimerCreated in history, or names one due at another
// time. Each timer reminder carries its TimerCreated's FireAt, so a firing or
// timer with no FireAt is matched by ID alone.
func judgeTimerFiring(history []*backend.HistoryEvent, tf *protos.TimerFiredEvent) (timerFiringVerdict, *protos.TimerCreatedEvent, string) {
	id := tf.GetTimerId()
	var created *protos.TimerCreatedEvent
	for _, e := range history {
		if fired := e.GetTimerFired(); fired != nil && fired.GetTimerId() == id {
			return timerFiringAlreadyFired, nil, fmt.Sprintf("timer %d has already fired", id)
		}
		if tc := e.GetTimerCreated(); tc != nil && e.GetEventId() == id {
			created = tc
		}
	}
	switch {
	case created == nil:
		return timerFiringNotCreated, nil, fmt.Sprintf("the workflow has not created timer %d", id)
	case created.GetFireAt() != nil && tf.GetFireAt() != nil && !created.GetFireAt().AsTime().Equal(tf.GetFireAt().AsTime()):
		return timerFiringOtherFireTime, created, fmt.Sprintf("it is due at %s, but timer %d is due at %s", tf.GetFireAt().AsTime().Format(time.RFC3339Nano), id, created.GetFireAt().AsTime().Format(time.RFC3339Nano))
	}
	return timerFiringMatches, created, ""
}

// rearmTimer puts back the reminder of timer id, created as created, at its
// saved fire time. A firing due at another time is the only job left for the
// timer when the turn that armed it upserted the saved timer's job away, so
// it is dropped only once the saved timer has its job again. If that job is
// still pending, this rewrites it with the same due time.
func (o *orchestrator) rearmTimer(ctx context.Context, state *wfenginestate.State, id int32, created *protos.TimerCreatedEvent) error {
	pending := &backend.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_TimerFired{
			TimerFired: &protos.TimerFiredEvent{TimerId: id, FireAt: created.GetFireAt()},
		},
	}
	return o.createTimer(ctx, pending, state.Generation, o.getExecutionStartedEvent(state).GetName())
}

// timerReminderName returns the deterministic reminder name for a timer with
// the given ID. Timer reminders use deterministic names (no random suffix) so
// they can be reliably deleted when no longer needed.
func timerReminderName(timerID int32) string {
	return reminderPrefixTimer + strconv.Itoa(int(timerID))
}

// eventTimerName extracts the external-event name an event timer guards,
// or ok=false for timers not associated with a WaitForSingleEvent.
func eventTimerName(tc *protos.TimerCreatedEvent) (string, bool) {
	if ee := tc.GetExternalEvent(); ee != nil {
		return strings.ToUpper(ee.GetName()), true
	}
	if tc.Name != nil && tc.GetOrigin() == nil {
		// TODO: We're doing `Name` matching for backwards compatibility.
		// By around v1.19 we should only match with
		// `origin.external_event` and remove the fallback logic.
		return strings.ToUpper(tc.GetName()), true
	}
	return "", false
}

func (o *orchestrator) createTimer(ctx context.Context, e *backend.HistoryEvent, generation uint64, workflowName string) error {
	ts := e.GetTimerFired()
	if ts == nil {
		return errors.New("invalid timer object for creating a timer reminder")
	}

	start := e.GetTimerFired().GetFireAt().AsTime()
	reminderName := timerReminderName(e.GetTimerFired().GetTimerId())
	data := &backend.DurableTimer{TimerEvent: e, Generation: generation}

	log.Debugf("Workflow actor '%s': creating reminder '%s' for the durable timer, duetime=%s", o.actorID, reminderName, start)

	if err := o.createTimerReminder(ctx, reminderName, data, start, workflowName); err != nil {
		return fmt.Errorf("actor '%s' failed to create reminder for timer: %w", o.actorID, err)
	}

	return nil
}

// createTimerReminder creates the timer's reminder. It carries the workflow
// name, so per-name limits count timers the same way as other turns.
func (o *orchestrator) createTimerReminder(ctx context.Context, name string, data proto.Message, start time.Time, workflowName string) error {
	actorType := o.actorTypeBuilder.Workflow(o.appID)
	dueTime := start.UTC().Format(time.RFC3339Nano)

	adata, err := anypb.New(data)
	if err != nil {
		return err
	}

	log.Debugf("Workflow actor '%s||%s': creating '%s' reminder with DueTime = '%s'", actorType, o.actorID, name, dueTime)

	req := &actorapi.CreateReminderRequest{
		ActorType: actorType,
		ActorID:   o.actorID,
		Data:      adata,
		DueTime:   dueTime,
		Name:      name,
		// One shot, retry forever, jittered interval. The timer's due time
		// is untouched; only the post-failure retry interval is jittered.
		FailurePolicy: common.RetryForeverPolicy(),
	}
	if workflowName != "" {
		req.ConcurrencyKey = &workflowName
	}
	return common.CreateReminderWithRetry(ctx, o.reminders, req)
}

// deleteCancelledEventTimers scans the workflow history to find timer reminders
// associated with WaitForSingleEvent calls where the event has been received
// before the timer fired, and deletes those now-unnecessary timer reminders.
// 1. Find all TimerCreated events associated with external events (origin.external_event or legacy Name field)
// 2. Remove any that have already fired (matching TimerFired events)
// 3. For each EventRaised, consume the oldest matching unfired timer created before it (FIFO order)
// 4. Delete the timer reminders for timers consumed by new EventRaised events
//
// EventRaised events in OldEvents participate in the pairing — reproducing
// the cancellations already performed by previous runs — but only timers
// consumed by EventRaised events in NewEvents trigger deletions. TimerCreated
// and TimerFired are scanned across both OldEvents and NewEvents.
func (o *orchestrator) deleteCancelledEventTimers(ctx context.Context, rs *protos.WorkflowRuntimeState) error {
	newEvents := rs.GetNewEvents()

	// Quick check: if there are no new events that could contain an
	// EventRaised, there's nothing to cancel.
	hasEventRaised := false
	for _, e := range newEvents {
		if e.GetEventRaised() != nil {
			hasEventRaised = true
			break
		}
	}
	if !hasEventRaised {
		return nil
	}

	// Each EventRaised consumes the oldest unfired event timer of the same
	// name created before it, in history order. Old-event pairings reproduce
	// cancellations done by previous runs; only timers consumed by this run's
	// new events are deleted. Without the replay, previously cancelled timers
	// would sit at the head of the FIFO and absorb every new cancellation,
	// leaking the reminder of the timer actually cancelled this run. The
	// created-before constraint ensures a timer guarding a still-armed wait
	// is never consumed ahead of its own event.
	pendingEventTimers := make(map[string][]int32)
	timerNameByID := make(map[int32]string)
	var cancelledTimerIDs []int32

	pair := func(events []*protos.HistoryEvent, collect bool) {
		for _, e := range events {
			switch {
			case e.GetTimerCreated() != nil:
				if name, ok := eventTimerName(e.GetTimerCreated()); ok {
					pendingEventTimers[name] = append(pendingEventTimers[name], e.GetEventId())
					timerNameByID[e.GetEventId()] = name
				}

			case e.GetTimerFired() != nil:
				id := e.GetTimerFired().GetTimerId()
				name, ok := timerNameByID[id]
				if !ok {
					continue
				}
				delete(timerNameByID, id)
				ids := pendingEventTimers[name]
				for i, tid := range ids {
					if tid == id {
						pendingEventTimers[name] = append(ids[:i], ids[i+1:]...)
						break
					}
				}

			case e.GetEventRaised() != nil:
				name := strings.ToUpper(e.GetEventRaised().GetName())
				ids := pendingEventTimers[name]
				if len(ids) == 0 {
					continue
				}
				id := ids[0]
				pendingEventTimers[name] = ids[1:]
				delete(timerNameByID, id)
				if collect {
					cancelledTimerIDs = append(cancelledTimerIDs, id)
				}
			}
		}
	}
	pair(rs.GetOldEvents(), false)
	pair(newEvents, true)

	if len(cancelledTimerIDs) == 0 {
		return nil
	}

	// Delete the timer reminders.
	actorType := o.actorTypeBuilder.Workflow(o.appID)
	for _, timerID := range cancelledTimerIDs {
		name := timerReminderName(timerID)
		log.Debugf("Workflow actor '%s': deleting cancelled event timer reminder '%s'", o.actorID, name)
		if err := o.reminders.Delete(ctx, &actorapi.DeleteReminderRequest{
			Name:      name,
			ActorType: actorType,
			ActorID:   o.actorID,
		}); err != nil {
			if s, ok := grpcstatus.FromError(err); ok && s.Code() == codes.NotFound {
				log.Debugf("Workflow actor '%s': timer reminder '%s' already deleted, ignoring", o.actorID, name)
				continue
			}
			return fmt.Errorf("actor '%s' failed to delete cancelled timer reminder '%s': %w", o.actorID, name, err)
		}
	}

	return nil
}
