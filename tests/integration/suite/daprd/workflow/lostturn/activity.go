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

package lostturn

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(activity))
}

// activity loses the first turn of a workflow that calls one activity: the
// turn dispatches the activity and then its save fails, so the turn runs
// again and dispatches the activity again. The activity is held until the
// second turn is saved, so its result cannot reach the workflow first.
//
// Activities run at least once, so a second run is within contract. The test
// checks that daprd's dispatch deduplication recognises the repeat and runs
// the activity once. It recognises a repeated dispatch by its
// TaskExecutionId, so it can only do so if the workflow code gives the same
// CallActivity the same TaskExecutionId each time it runs.
type activity struct {
	workflow *workflow.Workflow
}

func (a *activity) Setup(t *testing.T) []framework.Option {
	a.workflow = workflow.New(t,
		workflow.WithClusteredDeployment(false),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(
			exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_FAIL_TURN_SAVES", "1"),
		)),
	)

	return []framework.Option{
		framework.WithProcesses(a.workflow),
	}
}

func (a *activity) Run(t *testing.T, ctx context.Context) {
	a.workflow.WaitUntilRunning(t, ctx)

	var (
		lock    sync.Mutex
		execIDs []string
	)
	started := make(chan struct{}, 2)
	release := make(chan struct{})

	reg := a.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("lostturn-activity", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallActivity("work").Await(nil)
	}))
	require.NoError(t, reg.AddActivityN("work", func(actx task.ActivityContext) (any, error) {
		lock.Lock()
		execIDs = append(execIDs, actx.GetTaskExecutionID())
		lock.Unlock()
		started <- struct{}{}
		select {
		case <-release:
		case <-actx.Context().Done():
		}
		return nil, nil
	}))

	cl := a.workflow.BackendClient(t, ctx)
	id, err := cl.ScheduleNewWorkflow(ctx, "lostturn-activity")
	require.NoError(t, err)

	// The first turn dispatched the activity before its save failed.
	select {
	case <-started:
	case <-ctx.Done():
		require.Fail(t, "the activity never started")
	}

	// The turn has run again and been saved once the workflow is running.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		meta, ferr := cl.FetchWorkflowMetadata(ctx, id)
		if assert.NoError(c, ferr) {
			assert.Equal(c, protos.OrchestrationStatus_ORCHESTRATION_STATUS_RUNNING, meta.GetRuntimeStatus())
		}
	}, time.Second*30, time.Millisecond*10)

	close(release)

	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())

	lock.Lock()
	defer lock.Unlock()
	assert.Len(t, execIDs, 1,
		"the workflow scheduled the activity once, but it ran once per TaskExecutionId: %v", execIDs)
}
