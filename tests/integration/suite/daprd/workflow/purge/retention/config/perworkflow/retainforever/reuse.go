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
	suite.Register(new(reuse))
}

// reuse: an instance ID re-scheduled under a retainForever name
// drops the previous run's reminder, and one re-scheduled away from a
// retainForever name takes the new name's TTL.
type reuse struct {
	workflow *workflow.Workflow
}

func (r *reuse) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithDaprdOptions(0, fworkflow.RetentionPolicy(t, `
      workflows:
        - name: slow
          completed: "1h"
        - name: fast
          completed: "1s"
        - name: keep
          retainForever: true
`)))
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *reuse) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	reg := r.workflow.Registry()
	for _, name := range []string{"slow", "fast", "keep"} {
		require.NoError(t, reg.AddWorkflowN(name, func(*task.WorkflowContext) (any, error) {
			return nil, nil
		}))
	}
	cl := r.workflow.BackendClient(t, ctx)
	rows := fworkflow.InstanceRowCounter(t, ctx, r.workflow)

	run := func(t *testing.T, name string, id api.InstanceID) {
		t.Helper()
		_, err := cl.ScheduleNewWorkflow(ctx, name, api.WithInstanceID(id))
		require.NoError(t, err)
		_, err = cl.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
	}

	t.Run("to retainForever", func(t *testing.T) {
		const id = api.InstanceID("to-keep")
		run(t, "slow", id)
		r.workflow.Scheduler().WaitJobKeyCount(t, ctx, "||retention", func(n int) bool { return n == 1 })
		run(t, "keep", id)
		r.workflow.Scheduler().WaitJobKeyCount(t, ctx, "||retention", func(n int) bool { return n == 0 })
		assert.Positive(t, rows(t, string(id)), "a retainForever run must not be purged")
	})

	t.Run("from retainForever", func(t *testing.T) {
		const id = api.InstanceID("from-keep")
		run(t, "keep", id)
		// No completion wait: this run can be purged before the wait registers.
		_, err := cl.ScheduleNewWorkflow(ctx, "fast", api.WithInstanceID(id))
		require.NoError(t, err)
		fworkflow.WaitPurged(t, rows, string(id), "the new name's TTL did not purge the reused ID")
	})
}
