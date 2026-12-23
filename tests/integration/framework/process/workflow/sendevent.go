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
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/durabletask-go/api/protos"
)

// NextWorkflowItemFor returns the next workflow work item for instance id.
// Items for other instances are held until asked for.
func (r *RawWorker) NextWorkflowItemFor(t *testing.T, id string) *protos.WorkItem {
	t.Helper()
	for n, wi := range r.held {
		if wi.GetWorkflowRequest().GetInstanceId() == id {
			r.held = slices.Delete(r.held, n, n+1)
			return wi
		}
	}
	for {
		wi := r.NextWorkflowItem(t)
		if wi.GetWorkflowRequest().GetInstanceId() == id {
			return wi
		}
		r.held = append(r.held, wi)
	}
}

// Answer completes the turn of wi with actions.
func (r *RawWorker) Answer(t *testing.T, ctx context.Context, wi *protos.WorkItem, actions ...*protos.WorkflowAction) {
	t.Helper()
	_, err := r.client.CompleteWorkflowTask(ctx, &protos.WorkflowResponse{
		InstanceId:      wi.GetWorkflowRequest().GetInstanceId(),
		CompletionToken: wi.GetCompletionToken(),
		Actions:         actions,
	})
	require.NoError(t, err)
}

// SendEventAction sends event name with input to instance target.
func SendEventAction(id int32, target, name, input string, router *protos.TaskRouter) *protos.WorkflowAction {
	return &protos.WorkflowAction{
		Id: id,
		WorkflowActionType: &protos.WorkflowAction_SendEvent{SendEvent: &protos.SendEventAction{
			Instance: &protos.WorkflowInstance{InstanceId: target},
			Name:     name,
			Data:     wrapperspb.String(input),
		}},
		Router: router,
	}
}

// CompleteAction completes the workflow with status.
func CompleteAction(id int32, status protos.OrchestrationStatus) *protos.WorkflowAction {
	return &protos.WorkflowAction{
		Id: id,
		WorkflowActionType: &protos.WorkflowAction_CompleteWorkflow{CompleteWorkflow: &protos.CompleteWorkflowAction{
			WorkflowStatus: status,
			Result:         wrapperspb.String(`"done"`),
		}},
	}
}

// RaisedEvents returns the external events the turn of wi delivers.
func RaisedEvents(wi *protos.WorkItem) []*protos.EventRaisedEvent {
	var out []*protos.EventRaisedEvent
	for _, e := range wi.GetWorkflowRequest().GetNewEvents() {
		if er := e.GetEventRaised(); er != nil {
			out = append(out, er)
		}
	}
	return out
}

// HasOutbox reports whether the store holds a SendEvent outbox row for
// instance id.
func (w *Workflow) HasOutbox(t require.TestingT, ctx context.Context, id string) bool {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	return slices.ContainsFunc(w.DB().StateKeys(t, ctx), func(k string) bool {
		return strings.HasSuffix(k, "||"+id+"||send-event-outbox")
	})
}
