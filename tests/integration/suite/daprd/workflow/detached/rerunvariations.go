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
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(rerunbefore))
	suite.Register(new(rerunexplicit))
	suite.Register(new(rerunmulti))
	suite.Register(new(rerunchain))
}

// rerunbase holds what the rerun variations share: a "Spawned" workflow that
// counts its runs and a "flaky" activity that fails its first failures calls.
type rerunbase struct {
	workflow *workflow.Workflow
	spawned  atomic.Int64
	flaky    atomic.Int64
	failures int64
}

func (r *rerunbase) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t)
	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *rerunbase) start(t *testing.T, ctx context.Context, failures int64, caller task.Workflow) *client.TaskHubGrpcClient {
	t.Helper()
	r.failures = failures
	r.workflow.WaitUntilRunning(t, ctx)

	r.workflow.Registry().AddWorkflowN("Caller", caller)
	r.workflow.Registry().AddWorkflowN("Spawned", func(ctx *task.WorkflowContext) (any, error) {
		r.spawned.Add(1)
		return nil, nil
	})
	r.workflow.Registry().AddActivityN("ok", func(ctx task.ActivityContext) (any, error) {
		return nil, nil
	})
	r.workflow.Registry().AddActivityN("flaky", func(ctx task.ActivityContext) (any, error) {
		if r.flaky.Add(1) <= r.failures {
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
	return cl
}

func (r *rerunbase) rerun(t *testing.T, ctx context.Context, cl *client.TaskHubGrpcClient, id api.InstanceID, eventID uint32) (api.InstanceID, string) {
	t.Helper()
	newID, err := cl.RerunWorkflowFromEvent(ctx, id, eventID)
	require.NoError(t, err)
	meta, err := cl.WaitForWorkflowCompletion(ctx, newID)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus(), meta.GetFailureDetails())
	return newID, meta.GetOutput().GetValue()
}

// spawnBetweenActivities is "ok" (event 0), a detached spawn (event 1), then
// "flaky" (event 2). It returns the spawned instance ID.
func spawnBetweenActivities(opts func(ctx *task.WorkflowContext) []task.DetachedWorkflowOptions) task.Workflow {
	return func(ctx *task.WorkflowContext) (any, error) {
		if err := ctx.CallActivity("ok").Await(nil); err != nil {
			return nil, err
		}
		var o []task.DetachedWorkflowOptions
		if opts != nil {
			o = opts(ctx)
		}
		id, err := ctx.ScheduleNewDetachedWorkflow("Spawned", o...)
		if err != nil {
			return nil, err
		}
		if err := ctx.CallActivity("flaky").Await(nil); err != nil {
			return nil, err
		}
		return string(id), nil
	}
}

// rerunbefore is the control: a rerun from an event before the spawn does
// not keep the spawn in history, so it must spawn again under its own ID.
type rerunbefore struct{ rerunbase }

func (r *rerunbefore) Run(t *testing.T, ctx context.Context) {
	cl := r.start(t, ctx, 1, spawnBetweenActivities(nil))

	newID, out := r.rerun(t, ctx, cl, "caller", 0)
	assert.Equal(t, `"`+string(newID)+`-0"`, out)
	_, err := cl.WaitForWorkflowCompletion(ctx, newID+"-0")
	require.NoError(t, err)
	assert.EqualValues(t, 2, r.spawned.Load())
}

// rerunexplicit spawns with an explicit ID derived from the caller's instance
// ID, which changes on a rerun just like the default ID does.
type rerunexplicit struct{ rerunbase }

func (r *rerunexplicit) Run(t *testing.T, ctx context.Context) {
	cl := r.start(t, ctx, 1, spawnBetweenActivities(func(ctx *task.WorkflowContext) []task.DetachedWorkflowOptions {
		return []task.DetachedWorkflowOptions{task.WithDetachedWorkflowInstanceID(string(ctx.ID) + "-x")}
	}))

	newID, out := r.rerun(t, ctx, cl, "caller", 2)
	assert.Equal(t, `"caller-x"`, out)
	assert.EqualValues(t, 1, r.spawned.Load())
	_, err := cl.FetchWorkflowMetadata(ctx, newID+"-x")
	require.ErrorIs(t, err, api.ErrInstanceNotFound)
}

// rerunmulti reruns from between spawns: the two spawns before the rerun
// point keep their recorded IDs, the one after it is new.
type rerunmulti struct{ rerunbase }

func (r *rerunmulti) Run(t *testing.T, ctx context.Context) {
	cl := r.start(t, ctx, 1, func(ctx *task.WorkflowContext) (any, error) {
		ids := make([]string, 3)
		for i := range ids {
			if i == 2 {
				// Event 2, after the spawns at events 0 and 1.
				if err := ctx.CallActivity("flaky").Await(nil); err != nil {
					return nil, err
				}
			}
			id, err := ctx.ScheduleNewDetachedWorkflow("Spawned")
			if err != nil {
				return nil, err
			}
			ids[i] = string(id)
		}
		return ids, nil
	})

	newID, out := r.rerun(t, ctx, cl, "caller", 2)
	assert.JSONEq(t, `["caller-0","caller-1","`+string(newID)+`-2"]`, out)
	_, err := cl.WaitForWorkflowCompletion(ctx, newID+"-2")
	require.NoError(t, err)
	assert.EqualValues(t, 3, r.spawned.Load())
}

// rerunchain reruns a rerun: the second rerun replays a history that was
// itself copied, and must still see the first instance's spawn.
type rerunchain struct{ rerunbase }

func (r *rerunchain) Run(t *testing.T, ctx context.Context) {
	cl := r.start(t, ctx, 2, spawnBetweenActivities(nil))

	first, err := cl.RerunWorkflowFromEvent(ctx, "caller", 2)
	require.NoError(t, err)
	meta, err := cl.WaitForWorkflowCompletion(ctx, first)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_FAILED, meta.GetRuntimeStatus())

	_, out := r.rerun(t, ctx, cl, first, 2)
	assert.Equal(t, `"caller-0"`, out)
	assert.EqualValues(t, 1, r.spawned.Load())
}
