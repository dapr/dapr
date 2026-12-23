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

package accesspolicy

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(crossnscreate))
}

// crossnscreate ensures a sidecar in another namespace cannot start a
// workflow by calling the workflow actor directly when no
// WorkflowAccessPolicy is loaded.
type crossnscreate struct {
	workflow *workflow.Workflow
}

func (c *crossnscreate) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t,
		workflow.WithMTLS(t),
		workflow.WithSigning(false),
		workflow.WithAddOrchestrator(t, "wf", func(*task.WorkflowContext) (any, error) {
			return nil, nil
		}),
	)

	return []framework.Option{
		framework.WithProcesses(c.workflow),
	}
}

func (c *crossnscreate) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)
	client := c.workflow.BackendClient(t, ctx)

	d := c.workflow.Dapr()
	actorType := "dapr.internal." + d.Namespace() + "." + d.AppID() + ".workflow"
	create := func(t *testing.T, id string) *internalv1pb.InternalInvokeRequest {
		t.Helper()
		data, err := proto.Marshal(&protos.CreateWorkflowInstanceRequest{
			StartEvent: &protos.HistoryEvent{
				EventType: &protos.HistoryEvent_ExecutionStarted{
					ExecutionStarted: &protos.ExecutionStartedEvent{
						Name:             "wf",
						WorkflowInstance: &protos.WorkflowInstance{InstanceId: id},
					},
				},
			},
		})
		require.NoError(t, err)
		return internalv1pb.NewInternalInvokeRequest("CreateWorkflowInstance").
			WithActor(actorType, id).
			WithData(data).
			WithContentType("application/octet-stream")
	}

	otherNS := d.InternalGRPCClient(t, ctx, c.workflow.Sentry(), "attacker", "other-ns")
	_, err := otherNS.CallActor(ctx, create(t, "crossns"))
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	require.ErrorContains(t, err, "actors cannot be called across namespaces")

	sameNS := d.InternalGRPCClient(t, ctx, c.workflow.Sentry(), "other-app", d.Namespace())
	_, err = sameNS.CallActor(ctx, create(t, "samens"))
	require.NoError(t, err)
	meta, err := client.WaitForWorkflowCompletion(ctx, api.InstanceID("samens"))
	require.NoError(t, err)
	assert.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus())

	_, err = client.FetchWorkflowMetadata(ctx, api.InstanceID("crossns"))
	require.Error(t, err)
}
