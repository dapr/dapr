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
	suite.Register(new(rerunterminateremote))
}

// rerunterminateremote ensures a recursive terminate of a rerun does not
// terminate a running workflow of another app which is not its child but has
// the instance ID the rerun recorded for one.
type rerunterminateremote struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
}

func (r *rerunterminateremote) Setup(t *testing.T) []framework.Option {
	r.logline = logline.New(t, logline.WithStdoutLineContains(
		"ignoring terminate from workflow 'order-2', which is not its parent",
	))

	r.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithDaprdOptions(1, daprd.WithExecOptions(exec.WithStdout(r.logline.Stdout()))),
		workflow.WithAddOrchestrator(t, "Order", func(ctx *task.WorkflowContext) (any, error) {
			if err := ctx.CallChildWorkflow("Check",
				task.WithChildWorkflowAppID(r.workflow.DaprN(1).AppID()),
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
	)

	return []framework.Option{
		framework.WithProcesses(r.logline, r.workflow),
	}
}

func (r *rerunterminateremote) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)
	client := r.workflow.BackendClient(t, ctx)
	remote := r.workflow.BackendClientN(t, ctx, 1)

	_, err := client.ScheduleNewWorkflow(ctx, "Order", api.WithInstanceID("order-1"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, "order-1")
	require.NoError(t, err)

	// A running workflow under the ID a rerun of order-1 as order-2 gives
	// its child.
	_, err = remote.ScheduleNewWorkflow(ctx, "Payment", api.WithInstanceID("order-2:0000"))
	require.NoError(t, err)
	_, err = remote.WaitForWorkflowStart(ctx, "order-2:0000")
	require.NoError(t, err)

	_, err = client.RerunWorkflowFromEvent(ctx, "order-1", 0, api.WithRerunNewInstanceID("order-2"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowStart(ctx, "order-2")
	require.NoError(t, err)

	require.NoError(t, client.TerminateWorkflow(ctx, "order-2", api.WithRecursiveTerminate(true)))
	_, err = client.WaitForWorkflowCompletion(ctx, "order-2")
	require.NoError(t, err)

	r.logline.EventuallyFoundAll(t)

	require.NoError(t, remote.RaiseEvent(ctx, "order-2:0000", "settle"))
	meta, err := remote.WaitForWorkflowCompletion(ctx, "order-2:0000", api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus())
	assert.Equal(t, `"paid"`, meta.GetOutput().GetValue())
}
