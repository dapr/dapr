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

package tags

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(continueasnew))
}

// continueasnew checks a child keeps the tags it inherited after it continues
// as new.
type continueasnew struct {
	workflow *workflow.Workflow
}

func (c *continueasnew) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t)

	return []framework.Option{
		framework.WithProcesses(c.workflow),
	}
}

func (c *continueasnew) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	registry := c.workflow.Registry()
	require.NoError(t, registry.AddWorkflowN("parent", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallChildWorkflow("countdown",
			task.WithChildWorkflowInstanceID("countdown"),
			task.WithChildWorkflowInput(2),
			task.WithChildWorkflowInheritedTags("team", "tenant"),
		).Await(nil)
	}))
	require.NoError(t, registry.AddWorkflowN("countdown", func(ctx *task.WorkflowContext) (any, error) {
		var left int
		if err := ctx.GetInput(&left); err != nil {
			return nil, err
		}
		if left > 0 {
			ctx.ContinueAsNew(left - 1)
		}
		return nil, nil
	}))

	cl := c.workflow.BackendClient(t, ctx)
	id, err := cl.ScheduleNewWorkflow(ctx, "parent", api.WithInstanceID("parent"), api.WithTags(parentTags))
	require.NoError(t, err)
	waitCompleted(t, ctx, cl, id)

	// The input shows this is the child's third run, after it continued as
	// new twice.
	started := startEvent(t, ctx, cl, "countdown")
	assert.Equal(t, "0", started.GetInput().GetValue())
	assert.Equal(t, inherited, started.GetTags())
}
