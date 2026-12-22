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

package workflow

import (
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/dapr/dapr/pkg/actors/reserved"
	wfaclapi "github.com/dapr/dapr/pkg/apis/workflowaccesspolicy/v1alpha1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

const (
	suffixWorkflow = ".workflow"
	suffixActivity = ".activity"
)

// OperationType represents the type of workflow operation being performed.
type OperationType string

const (
	OperationTypeWorkflow OperationType = "workflow"
	OperationTypeActivity OperationType = "activity"
)

// ParseActorType determines if an actor type represents a workflow or activity
// actor. Returns the operation type and true if it is a workflow/activity actor,
// or empty string and false otherwise.
func ParseActorType(actorType string) (OperationType, bool) {
	if !strings.HasPrefix(actorType, reserved.InternalActorTypePrefix) {
		return "", false
	}

	switch {
	case strings.HasSuffix(actorType, suffixWorkflow):
		return OperationTypeWorkflow, true
	case strings.HasSuffix(actorType, suffixActivity):
		return OperationTypeActivity, true
	default:
		return "", false
	}
}

// WorkflowOperationFromMethod returns the WorkflowOperation for a workflow
// actor method. An empty operation with nil error means the method is not
// subject to access control (an internal/system method). AddWorkflowEvent's
// operation is encoded in the HistoryEvent payload; parsedAddEvent must be
// non-nil for that method so we don't unmarshal twice on the hot path.
func WorkflowOperationFromMethod(method string, parsedAddEvent *backend.HistoryEvent) (wfaclapi.WorkflowOperation, error) {
	switch method {
	case todo.CreateWorkflowInstanceMethod:
		return wfaclapi.WorkflowOperationSchedule, nil

	case todo.AddWorkflowEventMethod:
		if parsedAddEvent == nil {
			return "", errors.New("AddWorkflowEvent: parsed event is required to derive the operation")
		}
		return operationFromHistoryEvent(parsedAddEvent)

	case todo.PurgeWorkflowStateMethod, todo.RecursivePurgeWorkflowStateMethod:
		return wfaclapi.WorkflowOperationPurge, nil

	case todo.WaitForRuntimeStatus:
		return wfaclapi.WorkflowOperationGet, nil

	// RerunWorkflowInstance is the same-app second hop of a rerun and carries
	// a complete workflow state, so it is not an operation other apps may
	// invoke.
	case todo.ForkWorkflowHistory:
		return wfaclapi.WorkflowOperationRerun, nil

	default:
		return "", nil
	}
}

// ActivityNameFromExecute returns the activity name and (optionally) the
// propagated history from an Execute method payload. Activities are
// dispatched either as a raw HistoryEvent (legacy) or wrapped in an
// ActivityInvocation envelope that also carries propagated history. An
// empty name with nil history and nil error means the method is not
// Execute (no other activity methods are subject to access control).
func ActivityNameFromExecute(method string, data []byte) (string, *protos.PropagatedHistory, error) {
	if method != todo.ExecuteActivityMethod {
		return "", nil, nil
	}

	// Try the ActivityInvocation envelope first; fall back to a raw
	// HistoryEvent for rolling-upgrade compatibility with older daprds.
	var invocation protos.ActivityInvocation
	if envErr := proto.Unmarshal(data, &invocation); envErr == nil && invocation.GetHistoryEvent() != nil {
		ts := invocation.GetHistoryEvent().GetTaskScheduled()
		if ts == nil {
			return "", nil, errors.New("activity HistoryEvent missing TaskScheduled")
		}
		return ts.GetName(), invocation.GetPropagatedHistory(), nil
	}

	var his backend.HistoryEvent
	if err := proto.Unmarshal(data, &his); err != nil {
		return "", nil, fmt.Errorf("failed to unmarshal activity HistoryEvent: %w", err)
	}
	ts := his.GetTaskScheduled()
	if ts == nil {
		return "", nil, errors.New("activity HistoryEvent missing TaskScheduled")
	}
	return ts.GetName(), nil, nil
}

// WorkflowNameFromCreateRequest returns the workflow name and propagated
// history from a CreateWorkflowInstanceRequest payload.
func WorkflowNameFromCreateRequest(data []byte) (string, *protos.PropagatedHistory, error) {
	var req backend.CreateWorkflowInstanceRequest
	if err := proto.Unmarshal(data, &req); err != nil {
		return "", nil, fmt.Errorf("failed to unmarshal CreateWorkflowInstanceRequest: %w", err)
	}
	es := req.GetStartEvent().GetExecutionStarted()
	if es == nil {
		return "", nil, errors.New("CreateWorkflowInstanceRequest missing ExecutionStarted event")
	}
	return es.GetName(), req.GetPropagatedHistory(), nil
}

// IsCompletionEvent reports whether ev carries the outcome of a task the
// target workflow dispatched: an activity result or a child workflow's
// completion or failure. A completion is the reply to the workflow's own
// request, not an operation the sender performs on it, so no rule describes
// it and the access policy does not gate it. The orchestrator admits it only
// against the matching dispatch record.
func IsCompletionEvent(ev *backend.HistoryEvent) bool {
	return ev.GetTaskCompleted() != nil || ev.GetTaskFailed() != nil ||
		ev.GetChildWorkflowInstanceCompleted() != nil || ev.GetChildWorkflowInstanceFailed() != nil
}

func operationFromHistoryEvent(ev *backend.HistoryEvent) (wfaclapi.WorkflowOperation, error) {
	switch {
	case ev.GetExecutionTerminated() != nil:
		return wfaclapi.WorkflowOperationTerminate, nil
	case ev.GetEventRaised() != nil:
		return wfaclapi.WorkflowOperationRaise, nil
	case ev.GetExecutionSuspended() != nil:
		return wfaclapi.WorkflowOperationPause, nil
	case ev.GetExecutionResumed() != nil:
		return wfaclapi.WorkflowOperationResume, nil
	default:
		return "", fmt.Errorf("AddWorkflowEvent HistoryEvent has unsupported event type %T", ev.GetEventType())
	}
}
