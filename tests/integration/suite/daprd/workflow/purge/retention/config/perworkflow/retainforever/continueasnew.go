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
	"testing"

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
	suite.Register(new(continueasnew))
}

// continueasnew: retainForever survives continue-as-new
// generations.
type continueasnew struct {
	workflow *workflow.Workflow
}

func (r *continueasnew) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithDaprdOptions(0, fworkflow.RetentionPolicy(t, `
      completed: "1s"
      workflows:
        - name: can
          retainForever: true
`)))
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *continueasnew) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	reg := r.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("can", func(ctx *task.WorkflowContext) (any, error) {
		var n int
		if err := ctx.GetInput(&n); err != nil {
			return nil, err
		}
		if n < 3 {
			ctx.ContinueAsNew(n + 1)
		}
		return n, nil
	}))
	require.NoError(t, reg.AddWorkflowN("other", func(*task.WorkflowContext) (any, error) {
		return nil, nil
	}))
	cl := r.workflow.BackendClient(t, ctx)
	rows := fworkflow.InstanceRowCounter(t, ctx, r.workflow)

	id, err := cl.ScheduleNewWorkflow(ctx, "can", api.WithInput(0))
	require.NoError(t, err)
	meta, err := cl.WaitForWorkflowCompletion(ctx, id, api.WithFetchPayloads(true))
	require.NoError(t, err)
	require.Equal(t, "3", meta.GetOutput().GetValue())
	other, err := cl.ScheduleNewWorkflow(ctx, "other")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, other)
	require.NoError(t, err)

	fworkflow.WaitPurged(t, rows, string(other), "app-wide completed TTL did not purge other")
	assert.Positive(t, rows(t, string(id)), "a retainForever workflow must survive continue-as-new")
	r.workflow.Scheduler().WaitJobKeyCount(t, ctx, "||retention", func(n int) bool { return n == 0 })
}
