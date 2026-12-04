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
	suite.Register(new(rerun))
}

// rerun asserts that rerunning a caller from an event after a default-ID
// detached spawn does not spawn again. The rerun runs under a new instance
// ID, so the replayed code would compute a different default ID; it must
// instead see the ID recorded in history.
type rerun struct {
	workflow *workflow.Workflow
	spawned  atomic.Int64
	after    atomic.Int64
}

func (r *rerun) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t)
	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *rerun) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	r.workflow.Registry().AddWorkflowN("Caller", func(ctx *task.WorkflowContext) (any, error) {
		if err := ctx.CallActivity("before").Await(nil); err != nil {
			return nil, err
		}
		id, err := ctx.ScheduleNewDetachedWorkflow("Spawned")
		if err != nil {
			return nil, err
		}
		if err := ctx.CallActivity("after").Await(nil); err != nil {
			return nil, err
		}
		return string(id), nil
	})
	r.workflow.Registry().AddWorkflowN("Spawned", func(ctx *task.WorkflowContext) (any, error) {
		r.spawned.Add(1)
		return nil, nil
	})
	r.workflow.Registry().AddActivityN("before", func(ctx task.ActivityContext) (any, error) {
		return nil, nil
	})
	r.workflow.Registry().AddActivityN("after", func(ctx task.ActivityContext) (any, error) {
		if r.after.Add(1) == 1 {
			return nil, errors.New("first attempt fails")
		}
		return nil, nil
	})

	client := r.workflow.BackendClient(t, ctx)

	id, err := client.ScheduleNewWorkflow(ctx, "Caller", api.WithInstanceID("caller"))
	require.NoError(t, err)
	meta, err := client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_FAILED, meta.GetRuntimeStatus())

	_, err = client.WaitForWorkflowCompletion(ctx, "caller-0")
	require.NoError(t, err)

	// Event 0 is "before", 1 the detached spawn, 2 "after".
	newID, err := client.RerunWorkflowFromEvent(ctx, id, 2)
	require.NoError(t, err)
	meta, err = client.WaitForWorkflowCompletion(ctx, newID)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus(), meta.GetFailureDetails())
	assert.Equal(t, `"caller-0"`, meta.GetOutput().GetValue())

	assert.EqualValues(t, 1, r.spawned.Load())
	_, err = client.FetchWorkflowMetadata(ctx, api.InstanceID(string(newID)+"-0"))
	require.ErrorIs(t, err, api.ErrInstanceNotFound)

	hist, err := client.GetInstanceHistory(ctx, newID)
	require.NoError(t, err)
	var created []string
	for _, e := range hist.GetEvents() {
		if dw := e.GetDetachedWorkflowInstanceCreated(); dw != nil {
			created = append(created, dw.GetInstanceId())
		}
	}
	assert.Equal(t, []string{"caller-0"}, created)
}
