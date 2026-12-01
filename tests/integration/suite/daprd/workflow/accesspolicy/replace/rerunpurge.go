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

	"github.com/stretchr/testify/assert"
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
	suite.Register(new(rerunpurge))
}

// rerunpurge ensures a forced recursive purge of a rerun does not delete a
// running workflow which is not its child but has the instance ID the rerun
// recorded for one.
type rerunpurge struct {
	workflow *workflow.Workflow
}

func (r *rerunpurge) Setup(t *testing.T) []framework.Option {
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

func (r *rerunpurge) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)
	client := r.workflow.BackendClient(t, ctx)

	_, err := client.ScheduleNewWorkflow(ctx, "Order", api.WithInstanceID("order-1"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, "order-1")
	require.NoError(t, err)

	// A running workflow under the ID a rerun of order-1 as order-2 gives
	// its child.
	_, err = client.ScheduleNewWorkflow(ctx, "Payment", api.WithInstanceID("order-2:0000"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowStart(ctx, "order-2:0000")
	require.NoError(t, err)

	_, err = client.RerunWorkflowFromEvent(ctx, "order-1", 0, api.WithRerunNewInstanceID("order-2"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowStart(ctx, "order-2")
	require.NoError(t, err)
	require.NoError(t, client.RaiseEvent(ctx, "order-2", "continue"))
	_, err = client.WaitForWorkflowCompletion(ctx, "order-2")
	require.NoError(t, err)

	// The recursive purge another app sends.
	d := r.workflow.Dapr()
	other := d.InternalGRPCClient(t, ctx, r.workflow.Sentry(), "other-app", d.Namespace())
	_, err = other.CallActor(ctx, internalv1pb.NewInternalInvokeRequest(todo.RecursivePurgeWorkflowStateMethod).
		WithActor(r.workflow.WorkflowActorType(0), "order-2").
		WithMetadata(map[string][]string{todo.MetadataPurgeForce: {"true"}}))
	require.NoError(t, err)
	_, err = client.FetchWorkflowMetadata(ctx, "order-2")
	require.Error(t, err)

	require.NoError(t, client.RaiseEvent(ctx, "order-2:0000", "settle"))
	meta, err := client.WaitForWorkflowCompletion(ctx, "order-2:0000", api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, "Payment", meta.GetName())
	assert.Equal(t, `"paid"`, meta.GetOutput().GetValue())
}
