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
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(parkedresultsavefailed))
}

// parkedresultsavefailed is continueasnewsavefailed with the turn that runs
// again dispatching the activity while the first run's call is still in
// flight, so that dispatch waits on the call. Every result publish is held 3s
// (DAPR_WORKFLOW_TEST_ACTIVITY_PUBLISH_HOLD), and the first two turn saves are
// held 2s and fail: the first run's result reaches the workflow after the
// second turn dispatched, and is dropped, as its store still holds the first
// generation. The waiting dispatch must not take the dropped result for a
// delivery: the activity must run again and the workflow complete.
type parkedresultsavefailed struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
}

func (p *parkedresultsavefailed) Setup(t *testing.T) []framework.Option {
	p.logline = logline.New(t, logline.WithCaptureAll())
	p.workflow = workflow.New(t,
		workflow.WithFastPath(false),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(
			exec.WithEnvVars(t,
				"DAPR_WORKFLOW_TEST_FAIL_TURN_SAVES", "2",
				"DAPR_WORKFLOW_TEST_TURN_SAVE_HOLD", "2s",
				"DAPR_WORKFLOW_TEST_ACTIVITY_PUBLISH_HOLD", "3s",
			),
			exec.WithStdout(p.logline.Stdout()),
			exec.WithStderr(p.logline.Stderr()),
		)),
	)

	return []framework.Option{
		framework.WithProcesses(p.logline, p.workflow),
	}
}

func (p *parkedresultsavefailed) Run(t *testing.T, ctx context.Context) {
	p.workflow.WaitUntilRunning(t, ctx)

	var ran atomic.Int32
	reg := p.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("parked-save-failed", func(ctx *task.WorkflowContext) (any, error) {
		var generation int
		if err := ctx.GetInput(&generation); err != nil {
			return nil, err
		}
		if generation == 0 {
			ctx.ContinueAsNew(1)
			return nil, nil
		}
		var out string
		if err := ctx.CallActivity("parked-save-failed-act").Await(&out); err != nil {
			return nil, err
		}
		return out, nil
	}))
	require.NoError(t, reg.AddActivityN("parked-save-failed-act", func(task.ActivityContext) (any, error) {
		ran.Add(1)
		return workflow.DoneOutput, nil
	}))

	cl := p.workflow.BackendClient(t, ctx)
	id, err := cl.ScheduleNewWorkflow(ctx, "parked-save-failed", api.WithInput(0))
	require.NoError(t, err)

	wctx, cancel := context.WithTimeout(ctx, time.Second*20)
	defer cancel()
	meta, err := cl.WaitForWorkflowCompletion(wctx, id)
	require.NoError(t, err, "the workflow did not complete: a dispatch waiting on the call whose result was dropped took it for a delivery (the activity ran %d time(s))", ran.Load())
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	assert.Equal(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue())
	assert.Positive(t, p.logline.Count("following in-flight execution"), "no dispatch waited on the call in flight")
	assert.Positive(t, p.logline.Count("it was created or dispatched under another execution"), "no result was dropped")
}
