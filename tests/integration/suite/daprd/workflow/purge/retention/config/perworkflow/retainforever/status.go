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

package retainforever

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(status))
}

// status: retainForever holds for every terminal status, not
// only completed.
type status struct {
	workflow *workflow.Workflow
}

func (r *status) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithDaprdOptions(0, fworkflow.RetentionPolicy(t, `
      anyTerminal: "1s"
      workflows:
        - name: keep
          retainForever: true
`)))
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *status) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	reg := r.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("keep", func(ctx *task.WorkflowContext) (any, error) {
		if err := ctx.WaitForSingleEvent("go", time.Minute).Await(nil); err != nil {
			return nil, err
		}
		return nil, errors.New("boom")
	}))
	require.NoError(t, reg.AddWorkflowN("other", func(*task.WorkflowContext) (any, error) {
		return nil, errors.New("boom")
	}))
	cl := r.workflow.BackendClient(t, ctx)
	rows := fworkflow.InstanceRowCounter(t, ctx, r.workflow)

	failed, err := cl.ScheduleNewWorkflow(ctx, "keep")
	require.NoError(t, err)
	require.NoError(t, cl.RaiseEvent(ctx, failed, "go"))
	meta, err := cl.WaitForWorkflowCompletion(ctx, failed)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_FAILED, meta.GetRuntimeStatus())

	terminated, err := cl.ScheduleNewWorkflow(ctx, "keep")
	require.NoError(t, err)
	require.NoError(t, cl.TerminateWorkflow(ctx, terminated))
	meta, err = cl.WaitForWorkflowCompletion(ctx, terminated)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_TERMINATED, meta.GetRuntimeStatus())

	other, err := cl.ScheduleNewWorkflow(ctx, "other")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, other)
	require.NoError(t, err)

	// other ended last, so the 1s app-wide TTL has elapsed for both keeps.
	fworkflow.WaitPurged(t, rows, string(other), "app-wide anyTerminal TTL did not purge other")
	assert.Positive(t, rows(t, string(failed)), "a failed retainForever workflow must never be purged")
	assert.Positive(t, rows(t, string(terminated)), "a terminated retainForever workflow must never be purged")
	r.workflow.Scheduler().WaitJobKeyCount(t, ctx, "||retention", func(n int) bool { return n == 0 })
}
