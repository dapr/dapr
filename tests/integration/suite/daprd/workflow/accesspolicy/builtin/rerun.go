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

package builtin

import (
	"context"
	"testing"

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
	"github.com/dapr/kit/ptr"
)

func init() {
	suite.Register(new(rerun))
}

// rerun ensures another app cannot rerun a workflow daprd implements, which
// would run it with an input its own checks never saw.
type rerun struct {
	workflow *workflow.Workflow
}

func (r *rerun) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithMTLS(t))

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *rerun) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)
	client := r.workflow.BackendClient(t, ctx)

	// No such built-in workflow exists: the instance fails, which leaves a
	// finished instance under a built-in name.
	id, err := client.ScheduleNewWorkflow(ctx, "dapr.internal.mcp.payments.CallTool.transfer", api.WithInstanceID("builtin-1"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)

	d := r.workflow.Dapr()
	other := d.InternalGRPCClient(t, ctx, r.workflow.Sentry(), "other-app", d.Namespace())

	data, err := proto.Marshal(&protos.RerunWorkflowFromEventRequest{
		SourceInstanceID: string(id),
		NewInstanceID:    ptr.Of("builtin-2"),
	})
	require.NoError(t, err)

	_, err = other.CallActor(ctx, internalv1pb.NewInternalInvokeRequest("ForkWorkflowHistory").
		WithActor(r.workflow.WorkflowActorType(0), string(id)).
		WithData(data))
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	require.ErrorContains(t, err, "cannot rerun the built-in workflow")
}
