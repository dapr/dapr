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

package replace

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(purgechild))
}

// purgechild ensures a recursive purge requested by another app still purges
// the child workflows of the workflow purged.
type purgechild struct {
	workflow *workflow.Workflow
}

func (r *purgechild) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t,
		workflow.WithMTLS(t),
		workflow.WithAddOrchestrator(t, "Order", func(ctx *task.WorkflowContext) (any, error) {
			if err := ctx.CallChildWorkflow("Check").Await(nil); err != nil {
				_ = ctx.WaitForSingleEvent("continue", time.Hour).Await(nil)
				return "check failed", nil
			}
			return "checked", nil
		}),
		workflow.WithAddOrchestrator(t, "Check", func(*task.WorkflowContext) (any, error) {
			return "APPROVED", nil
		}),
		workflow.WithAddOrchestrator(t, "Payment", func(ctx *task.WorkflowContext) (any, error) {
			_ = ctx.WaitForSingleEvent("settle", time.Hour).Await(nil)
			return "paid", nil
		}),
	)

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *purgechild) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)
	client := r.workflow.BackendClient(t, ctx)

	_, err := client.ScheduleNewWorkflow(ctx, "Order", api.WithInstanceID("order-1"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, "order-1")
	require.NoError(t, err)

	_, err = client.FetchWorkflowMetadata(ctx, "order-1:0000")
	require.NoError(t, err)

	d := r.workflow.Dapr()
	other := d.InternalGRPCClient(t, ctx, r.workflow.Sentry(), "other-app", d.Namespace())
	_, err = other.CallActor(ctx, internalv1pb.NewInternalInvokeRequest(todo.RecursivePurgeWorkflowStateMethod).
		WithActor(r.workflow.WorkflowActorType(0), "order-1"))
	require.NoError(t, err)

	_, err = client.FetchWorkflowMetadata(ctx, "order-1")
	require.Error(t, err)
	_, err = client.FetchWorkflowMetadata(ctx, "order-1:0000")
	require.Error(t, err)
}
