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

package durable

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(continueasnewsavefailed))
}

// continueasnewsavefailed runs a workflow whose first generation continues as
// new at once, so the second generation's activity is dispatched in the first
// turn, and fails that turn's save (DAPR_WORKFLOW_TEST_FAIL_TURN_SAVES). The
// activity's result names the second generation's execution, which the store
// does not have, so the workflow drops it. The turn runs again, and the Go
// worker gives the activity the same TaskExecutionId, as the second
// generation's execution ID is derived from the first's. The activity must run
// again and the workflow complete: a retried dispatch that follows the first
// run's cached success would run nothing and leave the workflow waiting. The
// fast path is off, so no janitor dispatches the activity again. Every turn
// save is held (DAPR_WORKFLOW_TEST_TURN_SAVE_HOLD), so the first run's result
// waits on the workflow actor's lock while the failing turn holds it, and is
// judged before the retried turn takes the lock: unheld, the retried turn can
// save first and the result is then admitted as the second generation's.
type continueasnewsavefailed struct {
	workflow *workflow.Workflow
}

func (c *continueasnewsavefailed) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t,
		workflow.WithFastPath(false),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(exec.WithEnvVars(t,
			"DAPR_WORKFLOW_TEST_FAIL_TURN_SAVES", "1",
			"DAPR_WORKFLOW_TEST_TURN_SAVE_HOLD", "2s",
		))),
	)

	return []framework.Option{
		framework.WithProcesses(c.workflow),
	}
}

func (c *continueasnewsavefailed) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	var ran atomic.Int32
	reg := c.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("can-save-failed", func(ctx *task.WorkflowContext) (any, error) {
		var generation int
		if err := ctx.GetInput(&generation); err != nil {
			return nil, err
		}
		if generation == 0 {
			ctx.ContinueAsNew(1)
			return nil, nil
		}
		var out string
		if err := ctx.CallActivity("can-save-failed-act").Await(&out); err != nil {
			return nil, err
		}
		return out, nil
	}))
	require.NoError(t, reg.AddActivityN("can-save-failed-act", func(task.ActivityContext) (any, error) {
		ran.Add(1)
		return workflow.DoneOutput, nil
	}))

	cl := c.workflow.BackendClient(t, ctx)
	id, err := cl.ScheduleNewWorkflow(ctx, "can-save-failed", api.WithInput(0))
	require.NoError(t, err)

	wctx, cancel := context.WithTimeout(ctx, time.Second*15)
	defer cancel()
	meta, err := cl.WaitForWorkflowCompletion(wctx, id)
	require.NoError(t, err, "the workflow did not complete: its activity's result was dropped and the activity did not run again (it ran %d time(s))", ran.Load())
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	assert.Equal(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue())
	assert.GreaterOrEqual(t, ran.Load(), int32(2), "the activity whose result was dropped did not run again")
}
