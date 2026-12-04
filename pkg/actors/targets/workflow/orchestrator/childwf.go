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
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

// childStartPriority is the parent's resolved priority, given to its children.
// With no resolver the children get a copy of the parent's start value.
func (o *orchestrator) childStartPriority(es *protos.ExecutionStartedEvent) *protos.Priority {
	if o.workflowPriority == nil {
		if es.GetPriority() == nil {
			return nil
		}
		return proto.Clone(es.GetPriority()).(*protos.Priority)
	}
	startLevel, _ := config.PriorityLevelOf(es.GetPriority().GetPriorityLevel())
	level, weight := o.workflowPriority(es.GetName(), startLevel, es.GetPriority().GetFairnessWeight())
	return priorityOf(level, weight)
}

// priorityOf is the durabletask form of a resolved level name and weight,
// nil when both are unset.
func priorityOf(level string, weight uint32) *protos.Priority {
	if level == "" && weight == 0 {
		return nil
	}
	p := new(protos.Priority)
	if level != "" {
		p.PriorityLevel = config.PriorityLevelEnum(level).Enum()
	}
	if weight > 0 {
		p.FairnessWeight = &weight
	}
	return p
}

// childStartTags is the tags of the parent's start event es that
// InheritedTags names, given to its children. The engine starts a child with
// no tags of its own, so these are all it carries. Nil when es has none of
// them.
func (o *orchestrator) childStartTags(es *protos.ExecutionStartedEvent) map[string]string {
	var tags map[string]string
	for _, key := range o.inheritedTags {
		value, ok := es.GetTags()[key]
		if !ok {
			continue
		}
		if tags == nil {
			tags = make(map[string]string, len(o.inheritedTags))
		}
		tags[key] = value
	}
	return tags
}

func (o *orchestrator) callChildWorkflows(ctx context.Context, startEventName, parentExecutionID string, priority *protos.Priority, tags map[string]string, es []*protos.HistoryEvent, outgoingHistory map[int32]*protos.PropagatedHistory, enforceUnique bool) error {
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
					Priority:           priority,
					Tags:               tags,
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

		id := e.GetChildWorkflowInstanceCreated().GetInstanceId()
		req := internalsv1pb.NewInternalInvokeRequest(todo.CreateWorkflowInstanceMethod).
			WithActor(o.actorType, id).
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
