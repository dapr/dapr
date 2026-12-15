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
	suite.Register(new(child))
}

// child checks a child starts with its parent's values for the tags its call
// names, and no others: not the parent's other tags, and nothing for a name
// the parent has no tag for. A child whose call names none starts with no
// tags. The parent's history records what each child inherited.
type child struct {
	workflow *workflow.Workflow
}

func (c *child) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t)

	return []framework.Option{
		framework.WithProcesses(c.workflow),
	}
}

func (c *child) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	registry := c.workflow.Registry()
	require.NoError(t, registry.AddWorkflowN("parent", func(ctx *task.WorkflowContext) (any, error) {
		if err := ctx.CallChildWorkflow("leaf",
			task.WithChildWorkflowInstanceID("named"),
			task.WithChildWorkflowInheritedTags("team", "tenant", "absent"),
		).Await(nil); err != nil {
			return nil, err
		}
		return nil, ctx.CallChildWorkflow("leaf",
			task.WithChildWorkflowInstanceID("plain"),
		).Await(nil)
	}))
	require.NoError(t, registry.AddWorkflowN("leaf", func(*task.WorkflowContext) (any, error) {
		return nil, nil
	}))

	cl := c.workflow.BackendClient(t, ctx)
	id, err := cl.ScheduleNewWorkflow(ctx, "parent", api.WithInstanceID("parent"), api.WithTags(parentTags))
	require.NoError(t, err)
	waitCompleted(t, ctx, cl, id)

	assert.Equal(t, inherited, startEvent(t, ctx, cl, "named").GetTags())
	assert.Empty(t, startEvent(t, ctx, cl, "plain").GetTags())

	created := childrenCreated(t, ctx, cl, id)
	require.Len(t, created, 2)
	assert.Equal(t, inherited, created["named"].GetChildWorkflowInstanceCreated().GetTags())
	assert.Empty(t, created["plain"].GetChildWorkflowInstanceCreated().GetTags())
}
