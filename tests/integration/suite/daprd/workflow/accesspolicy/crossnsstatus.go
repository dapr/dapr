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

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(crossnsstatus))
}

// crossnsstatus ensures a sidecar in another namespace cannot read a
// workflow's metadata and input over CallActorStream when no
// WorkflowAccessPolicy is loaded.
type crossnsstatus struct {
	workflow *workflow.Workflow
}

func (c *crossnsstatus) Setup(t *testing.T) []framework.Option {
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

func (c *crossnsstatus) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)
	client := c.workflow.BackendClient(t, ctx)

	id, err := client.ScheduleNewWorkflow(ctx, "wf", api.WithInput("secret"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)

	d := c.workflow.Dapr()
	fetch := internalv1pb.NewInternalInvokeRequest("WaitForRuntimeStatus").
		WithActor("dapr.internal."+d.Namespace()+"."+d.AppID()+".workflow", string(id)).
		WithMetadata(map[string][]string{"MetadataFetchOnly": {"true"}})

	otherNS := d.InternalGRPCClient(t, ctx, c.workflow.Sentry(), "attacker", "other-ns")
	stream, err := otherNS.CallActorStream(ctx, fetch)
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	require.ErrorContains(t, err, "actors cannot be called across namespaces")

	sameNS := d.InternalGRPCClient(t, ctx, c.workflow.Sentry(), "other-app", d.Namespace())
	stream, err = sameNS.CallActorStream(ctx, fetch)
	require.NoError(t, err)
	resp, err := stream.Recv()
	require.NoError(t, err)
	var meta protos.WorkflowMetadata
	require.NoError(t, resp.GetMessage().GetData().UnmarshalTo(&meta))
	assert.Equal(t, `"secret"`, meta.GetInput().GetValue())
}
