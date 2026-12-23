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

package actors

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

// TestCreateWorkflowInstancePriority checks the backend's own check of the
// start priority, behind the one the durabletask API does for requests that
// come over gRPC.
func TestCreateWorkflowInstancePriority(t *testing.T) {
	t.Parallel()

	create := func(p *protos.Priority) *backend.CreateWorkflowInstanceRequest {
		return &backend.CreateWorkflowInstanceRequest{
			StartEvent: &backend.HistoryEvent{
				EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
					Name:             "wf",
					WorkflowInstance: &protos.WorkflowInstance{InstanceId: "wf1"},
					Priority:         p,
				}},
			},
		}
	}

	tests := map[string]struct {
		priority *protos.Priority
		accepted bool
	}{
		"no priority":                    {priority: nil, accepted: true},
		"a known level":                  {priority: &protos.Priority{PriorityLevel: protos.PriorityLevel_PRIORITY_LEVEL_HIGH.Enum()}, accepted: true},
		"an explicit unspecified level":  {priority: &protos.Priority{PriorityLevel: protos.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED.Enum(), FairnessWeight: new(uint32(3))}, accepted: true},
		"a level the enum does not have": {priority: &protos.Priority{PriorityLevel: protos.PriorityLevel(42).Enum()}, accepted: false},
		"a weight with no level":         {priority: &protos.Priority{FairnessWeight: new(uint32(3))}, accepted: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			abe := newMarkerTestBackend(t, func(context.Context, *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
				calls.Add(1)
				return new(internalsv1pb.InternalInvokeResponse), nil
			})

			err := abe.CreateWorkflowInstance(t.Context(), create(tc.priority))
			if tc.accepted {
				require.NoError(t, err)
				assert.Equal(t, int32(1), calls.Load(), "the start reaches the workflow actor")
				return
			}
			require.Equal(t, codes.InvalidArgument, status.Code(err), err)
			assert.Zero(t, calls.Load(), "a rejected start reaches no actor")
		})
	}
}
