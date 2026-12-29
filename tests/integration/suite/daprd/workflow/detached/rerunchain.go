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
package detached

import (
	"context"
	"errors"
	"sync/atomic"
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
	suite.Register(new(rerunchain))
}

// rerunchain reruns a rerun: the second rerun replays a history that was
// itself copied, and must still see the first instance spawn.
type rerunchain struct {
	workflow *workflow.Workflow
	spawned  atomic.Int64
	flaky    atomic.Int64
}

func (r *rerunchain) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t)
	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *rerunchain) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	r.workflow.Registry().AddWorkflowN("Caller", func(ctx *task.WorkflowContext) (any, error) {
		// "ok" is event 0, the detached spawn event 1, "flaky" event 2.
		if err := ctx.CallActivity("ok").Await(nil); err != nil {
			return nil, err
		}
		spawnedID, err := ctx.ScheduleNewDetachedWorkflow("Spawned")
		if err != nil {
			return nil, err
		}
		if err := ctx.CallActivity("flaky").Await(nil); err != nil {
			return nil, err
		}
		return string(spawnedID), nil
	})
	r.workflow.Registry().AddWorkflowN("Spawned", func(ctx *task.WorkflowContext) (any, error) {
		r.spawned.Add(1)
		return nil, nil
	})
	r.workflow.Registry().AddActivityN("ok", func(ctx task.ActivityContext) (any, error) {
		return nil, nil
	})
	r.workflow.Registry().AddActivityN("flaky", func(ctx task.ActivityContext) (any, error) {
		if r.flaky.Add(1) <= 2 {
			return nil, errors.New("fails first")
		}
		return nil, nil
	})

	cl := r.workflow.BackendClient(t, ctx)
	id, err := cl.ScheduleNewWorkflow(ctx, "Caller", api.WithInstanceID("caller"))
	require.NoError(t, err)
	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_FAILED, meta.GetRuntimeStatus())
	workflow.WaitForDetachedWorkflows(t, ctx, cl, id)

	first, err := cl.RerunWorkflowFromEvent(ctx, id, 2)
	require.NoError(t, err)
	meta, err = cl.WaitForWorkflowCompletion(ctx, first)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_FAILED, meta.GetRuntimeStatus())
	workflow.WaitForDetachedWorkflows(t, ctx, cl, first)

	newID, err := cl.RerunWorkflowFromEvent(ctx, first, 2)
	require.NoError(t, err)
	meta, err = cl.WaitForWorkflowCompletion(ctx, newID)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus(), meta.GetFailureDetails())
	workflow.WaitForDetachedWorkflows(t, ctx, cl, newID)
	assert.Equal(t, `"caller-0"`, meta.GetOutput().GetValue())
	assert.EqualValues(t, 1, r.spawned.Load())
}
