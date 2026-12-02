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

	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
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
