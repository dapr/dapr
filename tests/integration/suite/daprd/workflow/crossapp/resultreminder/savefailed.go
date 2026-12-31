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

package resultreminder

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
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(savefailed))
}

// savefailed fails the saves of the first two turns that dispatch an activity
// to another app (DAPR_WORKFLOW_TEST_FAIL_TURN_SAVES), with the result
// published through an activity-result reminder
// (DAPR_WORKFLOW_TEST_FORCE_RESULT_REMINDER). The workflow refuses the result
// as not yet durable. A turn that runs again follows the activity actor's
// cached success and runs nothing, so the reminder is the result's only copy.
// Every turn save is held 3s, so the third turn saves well after the
// scheduling window (1s here), also when a slow machine brings the result only
// during the second turn. The reminder must be refused, and fire again, until
// the third turn has saved, and the workflow complete.
type savefailed struct {
	workflow *workflow.Workflow
}

func (s *savefailed) Setup(t *testing.T) []framework.Option {
	s.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(exec.WithEnvVars(t,
			"DAPR_WORKFLOW_TEST_FAIL_TURN_SAVES", "2",
			"DAPR_WORKFLOW_TEST_TURN_SAVE_HOLD", "3s",
			"DAPR_WORKFLOW_TEST_SCHEDULING_DURABLE_WINDOW", "1s",
		))),
		workflow.WithDaprdOptions(1, daprd.WithExecOptions(exec.WithEnvVars(t,
			"DAPR_WORKFLOW_TEST_FORCE_RESULT_REMINDER", "true",
		))),
	)

	return []framework.Option{
		framework.WithProcesses(s.workflow),
	}
}

func (s *savefailed) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)

	var ran atomic.Int32
	require.NoError(t, s.workflow.Registry().AddWorkflowN("cross-app-save-failed", func(ctx *task.WorkflowContext) (any, error) {
		var out string
		if err := ctx.CallActivity("cross-app-save-failed-act",
			task.WithActivityAppID(s.workflow.DaprN(1).AppID()),
		).Await(&out); err != nil {
			return nil, err
		}
		return out, nil
	}))
	require.NoError(t, s.workflow.RegistryN(1).AddActivityN("cross-app-save-failed-act", func(task.ActivityContext) (any, error) {
		ran.Add(1)
		return workflow.DoneOutput, nil
	}))

	cl := s.workflow.BackendClients(t, ctx)[0]
	id, err := cl.ScheduleNewWorkflow(ctx, "cross-app-save-failed")
	require.NoError(t, err)

	wctx, cancel := context.WithTimeout(ctx, time.Second*30)
	defer cancel()
	meta, err := cl.WaitForWorkflowCompletion(wctx, id)
	require.NoError(t, err, "the workflow did not complete: its activity's result, held by a reminder, was dropped before the retried turn saved (the activity ran %d time(s))", ran.Load())
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	assert.Equal(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue())
	assert.Equal(t, int32(1), ran.Load(), "the retried turn must follow the cached call, or this test does not hold the reminder as the only copy")
}
