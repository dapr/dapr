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
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/events"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/messages"
	"github.com/dapr/dapr/pkg/config"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

// childStartPriority is the parent's entry, else its start level. The child's
// app applies its own default.
func (o *orchestrator) childStartPriority(es *protos.ExecutionStartedEvent) *protos.Priority {
	startLevel, _ := config.PriorityLevelOf(es.GetPriority().GetPriorityLevel())
	return priorityOf(o.priority.WorkflowSentPriority(es.GetName(), startLevel))
}

// turnPriority is the workflow's resolved priority, which orders its turns
// waiting for a workflow slot.
func (o *orchestrator) turnPriority(es *protos.ExecutionStartedEvent) todo.TurnPriority {
	startLevel, _ := config.PriorityLevelOf(es.GetPriority().GetPriorityLevel())
	tp := todo.TurnPriority{Name: es.GetName()}
	tp.Level, tp.Weight = o.priority.WorkflowPriority(tp.Name, startLevel)
	return tp
}

// priorityOf is the durabletask form of a resolved level name, nil when unset.
// The weight is not sent: each app takes it from its own Configuration.
func priorityOf(level string) *protos.Priority {
	if level == "" {
		return nil
	}
	return &protos.Priority{PriorityLevel: config.PriorityLevelEnum(level).Enum()}
}

// createdPriorities maps the created event id of each child started this
// turn to the call's priority, nil when the call set none. The applier adds
// that event to this turn's new events.
func createdPriorities(rs *backend.WorkflowRuntimeState) map[int32]*protos.Priority {
	created := make(map[int32]*protos.Priority)
	for _, e := range rs.GetNewEvents() {
		if c := e.GetChildWorkflowInstanceCreated(); c != nil {
			created[e.GetEventId()] = c.GetPriority()
		}
	}
	return created
}

func (o *orchestrator) callChildWorkflows(ctx context.Context, startEventName, parentExecutionID string, priority *protos.Priority, es []*protos.HistoryEvent, outgoingHistory map[int32]*protos.PropagatedHistory, enforceUnique bool) error {
	log.Debugf("Workflow actor '%s': calling %d child workflows", o.actorID, len(es))

	var errs []error
	for _, e := range es {
		createSO := e.GetChildWorkflowInstanceCreated()

		//nolint:protogetter
		startEvent := &protos.HistoryEvent{
			EventId:   -1,
			Timestamp: timestamppb.New(time.Now()),
			Router:    e.Router,
			EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{
					Name: createSO.Name,
					ParentInstance: &protos.ParentInstanceInfo{
						TaskScheduledId:  e.EventId,
						Name:             wrapperspb.String(startEventName),
						WorkflowInstance: &protos.WorkflowInstance{InstanceId: o.actorID, ExecutionId: wrapperspb.String(parentExecutionID)},
						AppID:            new(o.appID),
					},
					Input: createSO.Input,
					WorkflowInstance: &protos.WorkflowInstance{
						InstanceId:  createSO.InstanceId,
						ExecutionId: wrapperspb.String(uuid.New().String()),
					},
					ParentTraceContext: createSO.ParentTraceContext,
					Priority:           api.ResolvePriority(createSO.GetPriority(), priority),
					Tags:               createSO.Tags,
				},
			},
		}

		// A rerun names its children's instance IDs, or derives them from
		// the new instance ID its caller chose. They are new instances: one
		// must never replace a completed workflow already under that ID.
		createReq := &backend.CreateWorkflowInstanceRequest{
			StartEvent:              startEvent,
			EnforceUniqueInstanceId: enforceUnique,
		}
		if ph := outgoingHistory[e.GetEventId()]; ph != nil {
			o.warnUnsignedPropagation(fmt.Sprintf("child workflow '%s'", createSO.GetInstanceId()))
			createReq.PropagatedHistory = ph
		}

		reqP, err := proto.Marshal(createReq)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to marshal child workflow request: %w", err))
			continue
		}

		actorType := o.actorType
		if router := e.GetRouter(); router != nil && router.TargetAppID != nil {
			actorType = o.actorTypeBuilder.Workflow(router.GetTargetAppID())
		}
		id := e.GetChildWorkflowInstanceCreated().GetInstanceId()
		req := internalsv1pb.NewInternalInvokeRequest(todo.CreateWorkflowInstanceMethod).
			WithActor(actorType, id).
			WithData(reqP).
			WithContentType(invokev1.ProtobufContentType)

		_, err = o.router.Call(ctx, req)
		if err != nil {
			// If the call was denied by a workflow access policy, fail the
			// child orchestration immediately rather than retrying.
			if messages.IsPermissionDenied(err) {
				log.Warnf("Workflow actor '%s': child workflow denied by access policy: %v", o.actorID, err)
				if ferr := o.failChildWorkflowTask(ctx, e.GetEventId(), messages.ErrorTypeAccessPolicyDenied, messages.ErrorMessageAccessPolicyDenied); ferr != nil {
					errs = append(errs, ferr)
				}
				continue
			}
			// The target instance ID is occupied by another workflow. Fail the
			// awaited child task rather than retrying forever.
			if messages.IsAlreadyExists(err) {
				log.Warnf("Workflow actor '%s': child workflow instance ID '%s' already exists: %v", o.actorID, id, err)
				if ferr := o.failChildWorkflowTask(ctx, e.GetEventId(), messages.ErrorTypeAlreadyExists, messages.GRPCStatusMessage(err)); ferr != nil {
					errs = append(errs, ferr)
				}
				continue
			}
			errs = append(errs, fmt.Errorf("failed to call child workflow '%s': %w", id, err))
			continue
		}
	}

	return errors.Join(errs...)
}

// failChildWorkflowTask creates a ChildWorkflowInstanceFailed event on the
// parent orchestrator when the child workflow creation cannot succeed (e.g.
// rejected by a WorkflowAccessPolicy, or the target instance ID is already
// taken by another workflow). It uses a reminder-based approach to deliver the
// failure event in a fresh execution cycle, avoiding conflicts with the current
// run loop's ClearInbox/saveInternalState calls.
// taskScheduledID is the correlation ID that the parent orchestrator engine
// uses to match this failure with the original sub-orchestration request.
func (o *orchestrator) failChildWorkflowTask(ctx context.Context, taskScheduledID int32, errorType, errorMessage string) error {
	return o.failTaskViaReminder(ctx, &protos.HistoryEvent{
		EventType: events.NewChildWorkflowFailedEventType(taskScheduledID, errorType, errorMessage, false),
	})
}
