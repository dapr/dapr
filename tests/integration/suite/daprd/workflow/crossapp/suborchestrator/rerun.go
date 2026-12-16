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

package suborchestrator

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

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

// rerun checks a rerun of a parent in app0 starts its cross-app child again
// on app1, the only app with the child registered. Rerunning from the child
// call re-creates the child directly; rerunning from the step before it
// replays the parent, which calls the child again.
type rerun struct {
	workflow *workflow.Workflow
}

func (r *rerun) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithDaprds(2))
	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *rerun) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	targetAppID := r.workflow.DaprN(1).AppID()
	var steps, childRuns atomic.Int64

	r.workflow.Registry().AddWorkflowN("RerunXAppParent", func(wctx *task.WorkflowContext) (any, error) {
		if err := wctx.CallActivity("RerunXAppStep").Await(nil); err != nil {
			return nil, err
		}
		var out string
		if err := wctx.CallChildWorkflow("RerunXAppChild",
			task.WithChildWorkflowAppID(targetAppID),
		).Await(&out); err != nil {
			return nil, err
		}
		return out, nil
	})
	r.workflow.Registry().AddActivityN("RerunXAppStep", func(task.ActivityContext) (any, error) {
		steps.Add(1)
		return nil, nil
	})
	r.workflow.RegistryN(1).AddWorkflowN("RerunXAppChild", func(*task.WorkflowContext) (any, error) {
		childRuns.Add(1)
		return "ran on target", nil
	})

	parent := r.workflow.BackendClient(t, ctx)
	target := r.workflow.BackendClientN(t, ctx, 1)

	waitDone := func(t *testing.T, id api.InstanceID) {
		t.Helper()
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		meta, err := parent.WaitForWorkflowCompletion(wctx, id)
		require.NoError(t, err)
		require.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus(), meta.GetFailureDetails().GetErrorMessage())
		assert.JSONEq(t, `"ran on target"`, meta.GetOutput().GetValue())
	}
	childOnTarget := func(t *testing.T, childID api.InstanceID) {
		t.Helper()
		meta, err := target.FetchWorkflowMetadata(ctx, childID)
		require.NoError(t, err)
		assert.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus())
		_, err = parent.FetchWorkflowMetadata(ctx, childID)
		require.ErrorIs(t, err, api.ErrInstanceNotFound, "the child must not be started on the parent's app")
	}

	id, err := parent.ScheduleNewWorkflow(ctx, "RerunXAppParent", api.WithInstanceID("xapp-rerun"))
	require.NoError(t, err)
	waitDone(t, id)
	childOnTarget(t, "xapp-rerun:0001")
	require.Equal(t, int64(1), childRuns.Load())

	// Event 1 is the child call: the rerun re-creates the child itself.
	newID, err := parent.RerunWorkflowFromEvent(ctx, id, 1, api.WithRerunNewInstanceID("xapp-rerun-child"))
	require.NoError(t, err)
	waitDone(t, newID)
	childOnTarget(t, "xapp-rerun-child:0001")
	assert.Equal(t, int64(1), steps.Load(), "rerunning from the child call must not run the step again")
	assert.Equal(t, int64(2), childRuns.Load())

	// Event 0 is the step before it: the replayed parent calls the child.
	newID, err = parent.RerunWorkflowFromEvent(ctx, id, 0, api.WithRerunNewInstanceID("xapp-rerun-step"))
	require.NoError(t, err)
	waitDone(t, newID)
	childOnTarget(t, "xapp-rerun-step:0001")
	assert.Equal(t, int64(2), steps.Load())
	assert.Equal(t, int64(3), childRuns.Load())
}
