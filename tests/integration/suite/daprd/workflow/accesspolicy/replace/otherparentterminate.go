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

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(otherparentterminate))
}

// otherparentterminate ensures a recursive terminate of a rerun does not
// terminate the running child of a workflow of another app which has the
// same instance ID as the rerun.
type otherparentterminate struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
}

func (o *otherparentterminate) Setup(t *testing.T) []framework.Option {
	o.logline = logline.New(t, logline.WithStdoutLineContains(
		"ignoring terminate from workflow 'order-2', which is not its parent",
	))

	o.workflow = workflow.New(t,
		workflow.WithDaprds(3),
		workflow.WithDaprdOptions(1, daprd.WithExecOptions(exec.WithStdout(o.logline.Stdout()))),
		workflow.WithAddOrchestrator(t, "Order", func(ctx *task.WorkflowContext) (any, error) {
			if err := ctx.CallChildWorkflow("Check",
				task.WithChildWorkflowAppID(o.workflow.DaprN(1).AppID()),
			).Await(nil); err != nil {
				_ = ctx.WaitForSingleEvent("continue", time.Hour).Await(nil)
				return "check failed", nil
			}
			return "checked", nil
		}),
		workflow.WithAddWorkflowN(t, 1, "Check", func(*task.WorkflowContext) (any, error) {
			return "APPROVED", nil
		}),
		workflow.WithAddWorkflowN(t, 1, "Payment", func(ctx *task.WorkflowContext) (any, error) {
			_ = ctx.WaitForSingleEvent("settle", time.Hour).Await(nil)
			return "paid", nil
		}),
		workflow.WithAddWorkflowN(t, 2, "Checkout", func(ctx *task.WorkflowContext) (any, error) {
			var out string
			err := ctx.CallChildWorkflow("Payment",
				task.WithChildWorkflowAppID(o.workflow.DaprN(1).AppID()),
			).Await(&out)
			return out, err
		}),
	)

	return []framework.Option{
		framework.WithProcesses(o.logline, o.workflow),
	}
}

func (o *otherparentterminate) Run(t *testing.T, ctx context.Context) {
	o.workflow.WaitUntilRunning(t, ctx)
	client := o.workflow.BackendClient(t, ctx)
	host := o.workflow.BackendClientN(t, ctx, 1)
	owner := o.workflow.BackendClientN(t, ctx, 2)

	// The owner's order-2 has a running child on the host, order-2:0000.
	_, err := owner.ScheduleNewWorkflow(ctx, "Checkout", api.WithInstanceID("order-2"))
	require.NoError(t, err)
	_, err = host.WaitForWorkflowStart(ctx, "order-2:0000")
	require.NoError(t, err)

	_, err = client.ScheduleNewWorkflow(ctx, "Order", api.WithInstanceID("order-1"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, "order-1")
	require.NoError(t, err)

	// A rerun under the owner's instance ID records the same child ID.
	_, err = client.RerunWorkflowFromEvent(ctx, "order-1", 0, api.WithRerunNewInstanceID("order-2"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowStart(ctx, "order-2")
	require.NoError(t, err)

	require.NoError(t, client.TerminateWorkflow(ctx, "order-2", api.WithRecursiveTerminate(true)))
	_, err = client.WaitForWorkflowCompletion(ctx, "order-2")
	require.NoError(t, err)

	o.logline.EventuallyFoundAll(t)

	require.NoError(t, host.RaiseEvent(ctx, "order-2:0000", "settle"))
	meta, err := owner.WaitForWorkflowCompletion(ctx, "order-2", api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus())
	assert.Equal(t, `"paid"`, meta.GetOutput().GetValue())
}
