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
	suite.Register(new(rerun))
}

// rerun checks a rerun from the event that created a child starts the child
// again with the tags that event recorded. No workflow code runs to name them:
// the runtime starts that child itself, from the source's history. The rerun
// keeps its source's own tags.
type rerun struct {
	workflow *workflow.Workflow
}

func (r *rerun) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t)

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *rerun) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	registry := r.workflow.Registry()
	require.NoError(t, registry.AddWorkflowN("parent", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallChildWorkflow("leaf",
			task.WithChildWorkflowInstanceID("leaf"),
			task.WithChildWorkflowInheritedTags("team", "tenant"),
		).Await(nil)
	}))
	require.NoError(t, registry.AddWorkflowN("leaf", func(*task.WorkflowContext) (any, error) {
		return nil, nil
	}))

	cl := r.workflow.BackendClient(t, ctx)
	source, err := cl.ScheduleNewWorkflow(ctx, "parent", api.WithInstanceID("source"), api.WithTags(parentTags))
	require.NoError(t, err)
	waitCompleted(t, ctx, cl, source)

	// The child call is the parent's only action, so the event that created
	// the child is event 0.
	created, ok := childrenCreated(t, ctx, cl, source)["leaf"]
	require.True(t, ok, "the source created no child")
	require.Equal(t, int32(0), created.GetEventId())

	_, err = cl.RerunWorkflowFromEvent(ctx, source, 0, api.WithRerunNewInstanceID("rerun"))
	require.NoError(t, err)
	waitCompleted(t, ctx, cl, "rerun")

	assert.Equal(t, parentTags, startEvent(t, ctx, cl, "rerun").GetTags())

	// The rerun names the child it starts again after itself.
	rerunCreated := childrenCreated(t, ctx, cl, "rerun")
	require.Len(t, rerunCreated, 1)
	for childID, e := range rerunCreated {
		assert.NotEqual(t, "leaf", childID)
		assert.Equal(t, inherited, e.GetChildWorkflowInstanceCreated().GetTags())
		assert.Equal(t, inherited, startEvent(t, ctx, cl, api.InstanceID(childID)).GetTags())
	}
}
