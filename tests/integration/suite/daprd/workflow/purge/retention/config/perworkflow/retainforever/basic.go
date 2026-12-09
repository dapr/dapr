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
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(basic))
}

// basic: an entry with retainForever keeps its workflow out of the
// app-wide policy entirely.
type basic struct {
	workflow *workflow.Workflow
}

func (r *basic) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithDaprdOptions(0, fworkflow.RetentionPolicy(t, `
      completed: "1s"
      workflows:
        - name: keep
          retainForever: true
`)))
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *basic) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	reg := r.workflow.Registry()
	for _, name := range []string{"keep", "other"} {
		require.NoError(t, reg.AddWorkflowN(name, func(*task.WorkflowContext) (any, error) {
			return nil, nil
		}))
	}
	cl := r.workflow.BackendClient(t, ctx)
	rows := fworkflow.InstanceRowCounter(t, ctx, r.workflow)

	keep, err := cl.ScheduleNewWorkflow(ctx, "keep")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, keep)
	require.NoError(t, err)
	other, err := cl.ScheduleNewWorkflow(ctx, "other")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, other)
	require.NoError(t, err)

	// keep completed before other, so the 1s app-wide TTL has elapsed for it
	// by the time other is purged; only retainForever can have kept it.
	fworkflow.WaitPurged(t, rows, string(other), "app-wide completed TTL did not purge other")
	assert.Positive(t, rows(t, string(keep)), "a retainForever workflow must never be purged")
	r.workflow.Scheduler().WaitJobKeyCount(t, ctx, "||retention", func(n int) bool { return n == 0 })
}
