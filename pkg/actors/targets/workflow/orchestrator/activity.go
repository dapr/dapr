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
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/dedup"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/events"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/messages"
	"github.com/dapr/dapr/pkg/config"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	dtdedup "github.com/dapr/durabletask-go/backend/runtimestate/dedup"
)

// callActivities dispatches the pending TaskScheduled events. elide is the
// caller's certification that the janitor backstop is armed, allowing target
// hosts running the WorkflowsFastPath preview to skip the
// durable run-activity reminder; callers that cannot certify it (gate off,
// janitor create failed) pass false.
func (o *orchestrator) callActivities(ctx context.Context, es []*backend.HistoryEvent, state *wfenginestate.State, rs *backend.WorkflowRuntimeState, outgoingHistory map[int32]*protos.PropagatedHistory, elide bool) messages.DispatchResult {
	var dueTime time.Time
	if len(state.History) > 0 {
		dueTime = state.History[0].GetTimestamp().AsTime()
	} else {
		dueTime = state.Inbox[0].GetTimestamp().AsTime()
	}

	started := o.getExecutionStartedEvent(state)
	workflowName := started.GetName()
	// Read from the turn's runtime state, not the persisted history: a
	// ContinueAsNew turn dispatches the new generation's activities before it
	// saves, and its pinned execution ID is only in rs until then.
	executionID := rs.GetStartEvent().GetWorkflowInstance().GetExecutionId().GetValue()
	startPriority := started.GetPriority()
	if rs.GetStartEvent() != nil {
		startPriority = rs.GetStartEvent().GetPriority()
	}

	var result messages.DispatchResult
	for _, e := range es {
		// Don't redispatch activities whose resolution is already known to the
		// current generation's runtime state. We check rs.OldEvents/NewEvents
		// rather than state.History/state.Inbox because the persisted state has
		// not been updated yet for this work item; in particular after a
		// ContinueAsNew the persisted history still reflects the previous
		// generation, while rs has been reset by the engine and only contains
		// the current generation's events.
		if dedup.IsTaskAlreadyResolved(e, rs.GetOldEvents(), rs.GetNewEvents()) {
			log.Debugf("Workflow actor '%s': skipping dispatch of '%s::%d' - resolution already present", o.actorID, e.GetTaskScheduled().GetName(), e.GetEventId())
			continue
		}

		err := o.callActivity(ctx, e, dueTime, outgoingHistory[e.GetEventId()], workflowName, executionID, startPriority, elide, false)
		if err != nil {
			if errors.Is(err, todo.ErrDuplicateInvocation) {
				log.Warnf("Workflow actor '%s': activity invocation '%s::%d' was flagged as a duplicate and will be skipped", o.actorID, e.GetTaskScheduled().GetName(), e.GetEventId())
				continue
			}

			result.RecordFailure(e.GetEventId(), err)
			continue
		}
	}

	return result
}

func (o *orchestrator) callActivity(ctx context.Context, e *backend.HistoryEvent, dueTime time.Time, ph *protos.PropagatedHistory, workflowName, executionID string, start *protos.Priority, elide, redispatch bool) error {
	ts := e.GetTaskScheduled()
	if ts == nil {
		log.Warnf("Workflow actor '%s': unable to process task '%v'", o.actorID, e)
		return nil
	}

	// Only wrap in the ActivityInvocation envelope when there is propagated history to carry.
	var payload proto.Message = e
	if ph != nil {
		o.warnUnsignedPropagation(fmt.Sprintf("activity '%s::%d'", ts.GetName(), e.GetEventId()))
		payload = &protos.ActivityInvocation{
			HistoryEvent:      e,
			PropagatedHistory: ph,
		}
	}

	if err := o.activityPayloadOversize(ctx, payload, e, workflowName); err != nil {
		return err
	}

	invocationData, err := proto.Marshal(payload)
	if err != nil {
		return err
	}

	activityActorType := o.activityActorType
	if router := e.GetRouter(); router != nil && router.TargetAppID != nil {
		activityActorType = o.actorTypeBuilder.Activity(router.GetTargetAppID())
	}

	targetActorID := buildActivityActorID(o.actorID, e.GetEventId())

	o.activityResultAwaited.Store(true)

	log.Debugf("Workflow actor '%s': invoking execute method on activity actor '%s||%s'", o.actorID, activityActorType, targetActorID)

	meta := map[string][]string{
		todo.MetadataActivityReminderDueTime: {strconv.FormatInt(dueTime.UnixMilli(), 10)},
	}
	if elide {
		meta[todo.MetadataActivityLocalDrive] = []string{"true"}
	}
	if redispatch {
		meta[todo.MetadataActivityJanitorRedispatch] = []string{"true"}
	}
	if executionID != "" {
		meta[todo.MetadataParentExecutionID] = []string{executionID}
	}
	callLevel, _ := config.PriorityLevelOf(ts.GetPriority().GetPriorityLevel())
	startLevel, _ := config.PriorityLevelOf(start.GetPriorityLevel())
	level, weight := o.priority.ActivitySentPriority(workflowName, ts.GetName(), callLevel, startLevel)
	if level != "" {
		meta[todo.MetadataActivityPriorityLevel] = []string{level}
	}
	if weight > 0 {
		meta[todo.MetadataActivityFairnessWeight] = []string{strconv.FormatUint(uint64(weight), 10)}
	}

	if o.fastPath {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, redispatchCallTimeout)
		defer cancel()
	}

	_, err = o.router.Call(ctx, internalsv1pb.
		NewInternalInvokeRequest(todo.ExecuteActivityMethod).
		WithActor(activityActorType, targetActorID).
		WithMetadata(meta).
		WithData(invocationData).
		WithContentType(invokev1.ProtobufContentType),
	)
	if err != nil {
		// If the call was denied by a workflow access policy, fail the
		// activity task immediately rather than retrying.
		if messages.IsPermissionDenied(err) {
			log.Errorf("Workflow actor '%s': activity '%s' denied by workflow access policy: %v", o.actorID, ts.GetName(), err)
			return o.failActivityACL(ctx, e)
		}

		if router := e.GetRouter(); router != nil && router.TargetAppID != nil {
			return fmt.Errorf("failed to dispatch activity '%s' to remote app '%s' (the app may not be available): %w", ts.GetName(), router.GetTargetAppID(), err)
		}

		return fmt.Errorf("failed to invoke activity actor '%s' to execute '%s': %w", targetActorID, ts.GetName(), err)
	}

	return nil
}

// failActivityACL creates a TaskFailed event on the parent orchestrator when
// the activity call is rejected by a WorkflowAccessPolicy. Uses a reminder to
// deliver the event in a fresh execution cycle.
func (o *orchestrator) failActivityACL(ctx context.Context, e *backend.HistoryEvent) error {
	return o.failTaskViaReminder(ctx, &protos.HistoryEvent{
		EventType: events.NewTaskFailedEventType(e.GetEventId(), messages.ErrorTypeAccessPolicyDenied, messages.ErrorMessageAccessPolicyDenied, false),
	})
}

func buildActivityActorID(workflowID string, taskID int32) string {
	return common.ActivityActorID(workflowID, taskID)
}

// unresolvedScheduledTasks returns the TaskScheduled events in state.History
// that have no TaskCompleted/TaskFailed resolution in History or Inbox. These
// are activities whose dispatch was committed but whose outcome has not been
// observed; the janitor re-dispatches them as the durable re-driver for
// in-flight activities (which, under WorkflowsFastPath, have no
// run-activity reminder of their own). Timers and child workflows use
// different event kinds and cannot appear here; ContinueAsNew rewrites
// history per generation, so stale previous-generation events cannot either.
func unresolvedScheduledTasks(state *wfenginestate.State, pending []*backend.HistoryEvent) []*backend.HistoryEvent {
	resolved := make(map[int32]struct{})
	collect := func(events []*backend.HistoryEvent) {
		for _, e := range events {
			if kind, id, ok := dtdedup.Of(e); ok && kind == dtdedup.KindTask {
				resolved[id] = struct{}{}
			}
		}
	}
	collect(state.History)
	collect(state.Inbox)
	collect(pending)

	var unresolved []*backend.HistoryEvent
	for _, e := range state.History {
		if e.GetTaskScheduled() == nil {
			continue
		}
		if _, ok := resolved[e.GetEventId()]; ok {
			continue
		}
		unresolved = append(unresolved, e)
	}
	return unresolved
}
