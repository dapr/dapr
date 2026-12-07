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
	suite.Register(new(crossapp))
}

// crossapp checks a child on another app starts with its parent's values for
// the tags its call names.
type crossapp struct {
	workflow *workflow.Workflow
}

func (c *crossapp) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t, workflow.WithDaprds(2))

	return []framework.Option{
		framework.WithProcesses(c.workflow),
	}
}

func (c *crossapp) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)
	callee := c.workflow.DaprN(1).AppID()

	require.NoError(t, c.workflow.RegistryN(1).AddWorkflowN("leaf", func(*task.WorkflowContext) (any, error) {
		return nil, nil
	}))
	require.NoError(t, c.workflow.RegistryN(0).AddWorkflowN("parent", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallChildWorkflow("leaf",
			task.WithChildWorkflowAppID(callee),
			task.WithChildWorkflowInstanceID("remote"),
			task.WithChildWorkflowInheritedTags("team", "tenant"),
		).Await(nil)
	}))

	caller := c.workflow.BackendClientN(t, ctx, 0)
	calleeClient := c.workflow.BackendClientN(t, ctx, 1)
	id, err := caller.ScheduleNewWorkflow(ctx, "parent", api.WithInstanceID("parent"), api.WithTags(parentTags))
	require.NoError(t, err)
	waitCompleted(t, ctx, caller, id)

	assert.Equal(t, inherited, startEvent(t, ctx, calleeClient, "remote").GetTags())
}
