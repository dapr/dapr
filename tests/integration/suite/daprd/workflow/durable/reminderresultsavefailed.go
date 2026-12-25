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
	suite.Register(new(reminderresultsavefailed))
}

// reminderresultsavefailed is continueasnewsavefailed with the activity's
// result published through an activity-result reminder, the fallback when the
// workflow cannot be reached (DAPR_WORKFLOW_TEST_FORCE_RESULT_REMINDER). The
// activity actor keeps its success for the cache time, so the turn that runs
// again follows the cached call and runs nothing: the reminder is the result's
// only copy. Every turn save is held 3s, so that turn saves well after the
// scheduling window (2s here) and inside the cache time (15s here). The
// reminder must be refused, and fire again, until that turn has saved, and the
// workflow complete.
type reminderresultsavefailed struct {
	workflow *workflow.Workflow
}

func (r *reminderresultsavefailed) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t,
		workflow.WithFastPath(false),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(exec.WithEnvVars(t,
			"DAPR_WORKFLOW_TEST_FAIL_TURN_SAVES", "1",
			"DAPR_WORKFLOW_TEST_TURN_SAVE_HOLD", "3s",
			"DAPR_WORKFLOW_TEST_FORCE_RESULT_REMINDER", "true",
			"DAPR_WORKFLOW_TEST_SCHEDULING_DURABLE_WINDOW", "2s",
			"DAPR_WORKFLOW_TEST_INFLIGHT_CACHE_TTL", "15s",
		))),
	)

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *reminderresultsavefailed) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	var ran atomic.Int32
	reg := r.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("reminder-save-failed", func(ctx *task.WorkflowContext) (any, error) {
		var generation int
		if err := ctx.GetInput(&generation); err != nil {
			return nil, err
		}
		if generation == 0 {
			ctx.ContinueAsNew(1)
			return nil, nil
		}
		var out string
		if err := ctx.CallActivity("reminder-save-failed-act").Await(&out); err != nil {
			return nil, err
		}
		return out, nil
	}))
	require.NoError(t, reg.AddActivityN("reminder-save-failed-act", func(task.ActivityContext) (any, error) {
		ran.Add(1)
		return workflow.DoneOutput, nil
	}))

	cl := r.workflow.BackendClient(t, ctx)
	id, err := cl.ScheduleNewWorkflow(ctx, "reminder-save-failed", api.WithInput(0))
	require.NoError(t, err)

	wctx, cancel := context.WithTimeout(ctx, time.Second*20)
	defer cancel()
	meta, err := cl.WaitForWorkflowCompletion(wctx, id)
	require.NoError(t, err, "the workflow did not complete: its activity's result, held by a reminder, was dropped before the retried turn saved (the activity ran %d time(s))", ran.Load())
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	assert.Equal(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue())
}
