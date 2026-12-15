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
	suite.Register(new(child))
}

// child: retainForever follows the instance's own name, so it
// neither spreads from a parent to its child nor from a child to its parent.
type child struct {
	workflow *workflow.Workflow
}

func (r *child) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithDaprdOptions(0, fworkflow.RetentionPolicy(t, `
      completed: "1s"
      workflows:
        - name: keepparent
          retainForever: true
        - name: keepchild
          retainForever: true
`)))
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *child) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	const childA, childB = "child-a", "child-b"
	reg := r.workflow.Registry()
	for _, name := range []string{"quick", "keepchild"} {
		require.NoError(t, reg.AddWorkflowN(name, func(*task.WorkflowContext) (any, error) {
			return nil, nil
		}))
	}
	require.NoError(t, reg.AddWorkflowN("keepparent", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallChildWorkflow("quick", task.WithChildWorkflowInstanceID(childA)).Await(nil)
	}))
	require.NoError(t, reg.AddWorkflowN("parent", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallChildWorkflow("keepchild", task.WithChildWorkflowInstanceID(childB)).Await(nil)
	}))
	cl := r.workflow.BackendClient(t, ctx)
	rows := fworkflow.InstanceRowCounter(t, ctx, r.workflow)

	keepParent, err := cl.ScheduleNewWorkflow(ctx, "keepparent")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, keepParent)
	require.NoError(t, err)
	parent, err := cl.ScheduleNewWorkflow(ctx, "parent")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, parent)
	require.NoError(t, err)

	// parent completed last, so the 1s app-wide TTL has elapsed for all four.
	fworkflow.WaitPurged(t, rows, string(parent), "app-wide TTL did not purge the parent of a retainForever child")
	fworkflow.WaitPurged(t, rows, childA, "app-wide TTL did not purge the child of a retainForever parent")
	assert.Positive(t, rows(t, string(keepParent)), "a retainForever parent must not be purged")
	assert.Positive(t, rows(t, childB), "a retainForever child must not be purged")
}
