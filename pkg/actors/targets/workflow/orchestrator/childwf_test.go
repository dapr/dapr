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
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
)

func TestChildStartTags(t *testing.T) {
	t.Parallel()

	started := &protos.ExecutionStartedEvent{
		Name: "parent",
		Tags: map[string]string{"started-by": "alice", "team": "payments"},
	}

	o := &orchestrator{factory: &factory{}}
	assert.Nil(t, o.childStartTags(started), "no tags named: none given")

	o = &orchestrator{factory: &factory{inheritedTags: []string{"started-by", "tenant"}}}
	got := o.childStartTags(started)
	assert.Equal(t, map[string]string{"started-by": "alice"}, got, "the named tags the parent has, and no others")
	got["started-by"] = "mallory"
	assert.Equal(t, "alice", started.GetTags()["started-by"], "a new map, not the parent's")

	assert.Nil(t, o.childStartTags(&protos.ExecutionStartedEvent{Tags: map[string]string{"team": "payments"}}), "a parent with none of the named tags")
	assert.Nil(t, o.childStartTags(&protos.ExecutionStartedEvent{}), "a parent with no tags")
}

// TestRunWorkflowChildTags checks the start events a run sends to the
// workflows it starts.
func TestRunWorkflowChildTags(t *testing.T) {
	t.Parallel()

	// run drives one turn of a root workflow, the harness's orchestrator,
	// tagged started-by and team. The turn starts a child and a detached
	// workflow. run returns the start events sent, by instance ID.
	run := func(t *testing.T, inheritedTags []string) map[string]*protos.ExecutionStartedEvent {
		t.Helper()

		start := &backend.HistoryEvent{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
				Name:             "Parent",
				WorkflowInstance: &protos.WorkflowInstance{InstanceId: notifyChildID, ExecutionId: wrapperspb.String("exec-1")},
				Tags:             map[string]string{"started-by": "alice", "team": "payments"},
			}},
		}
		history := []*backend.HistoryEvent{{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}},
		}, start}
		inbox := []*backend.HistoryEvent{{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "go"}},
		}}

		scheduler := func(_ context.Context, wi *backend.WorkflowWorkItem) error {
			wi.State.NewEvents = append(wi.State.NewEvents,
				&backend.HistoryEvent{
					EventId: 0, Timestamp: timestamppb.Now(),
					EventType: &protos.HistoryEvent_ChildWorkflowInstanceCreated{ChildWorkflowInstanceCreated: &protos.ChildWorkflowInstanceCreatedEvent{
						Name:       "Child",
						InstanceId: "child",
					}},
				},
				&backend.HistoryEvent{
					EventId: 1, Timestamp: timestamppb.Now(),
					EventType: &protos.HistoryEvent_DetachedWorkflowInstanceCreated{DetachedWorkflowInstanceCreated: &protos.DetachedWorkflowInstanceCreatedEvent{
						InstanceId: "detached",
					}},
				},
			)
			wi.State.PendingMessages = []*backend.WorkflowRuntimeStateMessage{
				{TargetInstanceId: "child", HistoryEvent: &backend.HistoryEvent{
					EventId: -1, Timestamp: timestamppb.Now(),
					EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
						Name:             "Child",
						WorkflowInstance: &protos.WorkflowInstance{InstanceId: "child"},
						ParentInstance: &protos.ParentInstanceInfo{
							TaskScheduledId:  0,
							WorkflowInstance: &protos.WorkflowInstance{InstanceId: notifyChildID, ExecutionId: wrapperspb.String("exec-1")},
						},
					}},
				}},
				{TargetInstanceId: "detached", HistoryEvent: &backend.HistoryEvent{
					EventId: -1, Timestamp: timestamppb.Now(),
					EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
						Name:             "Detached",
						WorkflowInstance: &protos.WorkflowInstance{InstanceId: "detached"},
						Tags:             map[string]string{"own": "yes"},
					}},
				}},
			}
			wi.Properties[todo.CallbackChannelProperty].(chan bool) <- true
			return nil
		}

		h := newNotifyHarness(t, history, inbox, false, scheduler)
		h.orch.inheritedTags = inheritedTags
		st := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "dapr.internal.default.testapp.workflow", ActivityActorType: "dapr.internal.default.testapp.activity"})
		for _, e := range history {
			st.AddToHistory(e)
		}
		for _, e := range inbox {
			st.AddToInbox(e)
		}
		h.orch.state = st
		h.orch.rstate = runtimestate.NewWorkflowRuntimeState(notifyChildID, nil, history)
		h.orch.ometa = h.orch.ometaFromState(h.orch.rstate, start.GetExecutionStarted())

		completed, err := h.orch.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-er-1"})
		require.NoError(t, err)
		assert.Equal(t, todo.RunCompletedFalse, completed)

		h.lock.Lock()
		defer h.lock.Unlock()
		sent := make(map[string]*protos.ExecutionStartedEvent, 2)
		for _, call := range h.calls {
			if call.GetMessage().GetMethod() != todo.CreateWorkflowInstanceMethod {
				continue
			}
			var create backend.CreateWorkflowInstanceRequest
			require.NoError(t, proto.Unmarshal(call.GetMessage().GetData().GetValue(), &create))
			started := create.GetStartEvent().GetExecutionStarted()
			sent[started.GetWorkflowInstance().GetInstanceId()] = started
		}
		require.Len(t, sent, 2)
		return sent
	}

	t.Run("a child takes the named tags its parent has", func(t *testing.T) {
		t.Parallel()
		sent := run(t, []string{"started-by", "tenant"})
		assert.Equal(t, map[string]string{"started-by": "alice"}, sent["child"].GetTags())
		assert.Equal(t, map[string]string{"own": "yes"}, sent["detached"].GetTags(),
			"a detached workflow has no parent and keeps its own tags")
	})

	t.Run("with no tags named, a child takes none", func(t *testing.T) {
		t.Parallel()
		sent := run(t, nil)
		assert.Empty(t, sent["child"].GetTags())
		assert.Equal(t, map[string]string{"own": "yes"}, sent["detached"].GetTags())
	})
}

// TestCallChildWorkflowsTags checks the start event a rerun sends to the
// children its source had not finished.
func TestCallChildWorkflowsTags(t *testing.T) {
	t.Parallel()

	var created []*backend.CreateWorkflowInstanceRequest
	router := routerfake.New().WithCallFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
		assert.Equal(t, todo.CreateWorkflowInstanceMethod, req.GetMessage().GetMethod())
		var create backend.CreateWorkflowInstanceRequest
		if err := proto.Unmarshal(req.GetMessage().GetData().GetValue(), &create); err != nil {
			return nil, err
		}
		created = append(created, &create)
		return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: http.StatusOK}}, nil
	})
	o := &orchestrator{
		factory: &factory{appID: "testapp", actorType: "workflow", router: router},
		actorID: "rerun",
	}

	childCreated := &protos.HistoryEvent{
		EventId:   3,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ChildWorkflowInstanceCreated{ChildWorkflowInstanceCreated: &protos.ChildWorkflowInstanceCreatedEvent{
			Name:       "child",
			InstanceId: "rerun:0003",
		}},
	}
	tags := map[string]string{"started-by": "alice"}
	require.NoError(t, o.callChildWorkflows(t.Context(), "parent", "exec-1", nil, tags, []*protos.HistoryEvent{childCreated}, nil, true))

	require.Len(t, created, 1)
	started := created[0].GetStartEvent().GetExecutionStarted()
	assert.Equal(t, tags, started.GetTags())
	assert.Equal(t, "parent", started.GetParentInstance().GetName().GetValue())
	assert.Equal(t, "exec-1", started.GetParentInstance().GetWorkflowInstance().GetExecutionId().GetValue())
	assert.True(t, created[0].GetEnforceUniqueInstanceId())
}
