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

// TestCallChildWorkflowsTags checks that a rerun starts a child its source had
// not finished with the tags the child's creation event recorded.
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

	tags := map[string]string{"started-by": "alice"}
	childCreated := &protos.HistoryEvent{
		EventId:   3,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ChildWorkflowInstanceCreated{ChildWorkflowInstanceCreated: &protos.ChildWorkflowInstanceCreatedEvent{
			Name:       "child",
			InstanceId: "rerun:0003",
			Tags:       tags,
		}},
	}
	require.NoError(t, o.callChildWorkflows(t.Context(), "parent", "exec-1", nil, []*protos.HistoryEvent{childCreated}, nil, true))

	require.Len(t, created, 1)
	started := created[0].GetStartEvent().GetExecutionStarted()
	assert.Equal(t, tags, started.GetTags())
	assert.Equal(t, "parent", started.GetParentInstance().GetName().GetValue())
	assert.Equal(t, "exec-1", started.GetParentInstance().GetWorkflowInstance().GetExecutionId().GetValue())
	assert.True(t, created[0].GetEnforceUniqueInstanceId())
}
