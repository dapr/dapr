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
	suite.Register(new(purge))
}

// purge: retainForever only stops the automatic purge; an
// explicit purge still removes the instance.
type purge struct {
	workflow *workflow.Workflow
}

func (r *purge) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithDaprdOptions(0, fworkflow.RetentionPolicy(t, `
      completed: "1h"
      workflows:
        - name: keep
          retainForever: true
`)))
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *purge) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	require.NoError(t, r.workflow.Registry().AddWorkflowN("keep", func(*task.WorkflowContext) (any, error) {
		return nil, nil
	}))
	cl := r.workflow.BackendClient(t, ctx)
	rows := fworkflow.InstanceRowCounter(t, ctx, r.workflow)

	id, err := cl.ScheduleNewWorkflow(ctx, "keep")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	require.Positive(t, rows(t, string(id)))

	require.NoError(t, cl.PurgeWorkflowState(ctx, id))
	assert.Equal(t, 0, rows(t, string(id)), "an explicit purge must remove a retainForever workflow")
}
