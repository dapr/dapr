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

package lostturn

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(timer))
}

// timer loses the first turn of a workflow that waits on a durable timer:
// the turn arms the timer's reminder and then its save fails. Every turn save
// is held past the timer's fire time, so the reminder fires while the first
// turn is still running, and the turn runs again with the firing in it.
//
// The timer must not complete, in workflow time, before the time it was set
// to fire at. The turn that runs again creates the timer afresh, with a later
// fire time, under the task ID of the timer the lost turn armed, and the lost
// turn's firing is in the same turn. A firing matched to its timer by task ID
// alone completes the new timer at the instant it was created.
type timer struct {
	workflow *workflow.Workflow
}

const timerDelay = time.Second

func (r *timer) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t,
		workflow.WithClusteredDeployment(false),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(
			exec.WithEnvVars(t,
				"DAPR_WORKFLOW_TEST_FAIL_TURN_SAVES", "1",
				"DAPR_WORKFLOW_TEST_TURN_SAVE_HOLD", (3*timerDelay).String(),
			),
		)),
	)

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *timer) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	type times struct {
		Created time.Time `json:"created"`
		FireAt  time.Time `json:"fireAt"`
		Fired   time.Time `json:"fired"`
	}

	require.NoError(t, r.workflow.Registry().AddWorkflowN("lostturn-timer", func(ctx *task.WorkflowContext) (any, error) {
		created := ctx.CurrentTimeUtc
		if err := ctx.CreateTimer(timerDelay).Await(nil); err != nil {
			return nil, err
		}
		return times{Created: created, FireAt: created.Add(timerDelay), Fired: ctx.CurrentTimeUtc}, nil
	}))

	cl := r.workflow.BackendClient(t, ctx)
	id, err := cl.ScheduleNewWorkflow(ctx, "lostturn-timer")
	require.NoError(t, err)

	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	require.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())

	var got times
	require.NoError(t, json.Unmarshal([]byte(meta.GetOutput().GetValue()), &got))
	assert.False(t, got.Fired.Before(got.FireAt),
		"the %s timer created at workflow time %s completed at workflow time %s, %s before its fire time %s",
		timerDelay, got.Created.Format(time.RFC3339Nano), got.Fired.Format(time.RFC3339Nano),
		got.FireAt.Sub(got.Fired), got.FireAt.Format(time.RFC3339Nano))
}
