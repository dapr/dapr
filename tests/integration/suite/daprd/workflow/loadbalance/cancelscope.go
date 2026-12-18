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

package loadbalance

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(cancelscope))
}

// cancelscope covers a workflow whose instance ID equals the executor key of
// another workflow's running activity, so both share one executor actor. A
// turn of that workflow is cancelled through the executor actor while the
// activity's waiter watches it. The activity must not be cancelled with it:
// it runs once and its workflow completes.
//
// Activities run on daprd 0. A new daprd joins and takes about half of their
// keys, so daprd 0 watches those executor actors on it. The new daprd's
// worker then disconnects. With no worker, the new daprd cancels each turn
// at once when it is registered, and keeps its actor types for
// DAPR_WORKFLOW_TEST_SWEEP_HOLD. Each colliding workflow whose key moved then
// gets an event, so its turn is registered on the new daprd and cancelled.
// Its wait uses the watch stream (DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK),
// as when its executor key is on another daprd, so the cancellation goes to
// the executor actor the activity's waiter watches.
type cancelscope struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
	appID    string
}

const (
	cancelscopeInstances = 24
	cancelscopeHold      = 5 * time.Second
)

func (c *cancelscope) Setup(t *testing.T) []framework.Option {
	c.appID = uuid.NewString()
	c.logline = logline.New(t, logline.WithCaptureAll())
	c.workflow = workflow.New(t,
		workflow.WithDaprds(1),
		workflow.WithClusteredDeployment(true),
		// The turns are cancelled as they register on a daprd with no
		// worker. The staged operations preview fails such a turn before it
		// registers, and stages its event instead.
		workflow.WithStagedOperations(false),
		workflow.WithDaprdOptions(0, daprd.WithAppID(c.appID)),
	)

	return []framework.Option{
		framework.WithProcesses(c.logline, c.workflow),
	}
}

func (c *cancelscope) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var ran atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("cancelscope", func(ctx *task.WorkflowContext) (any, error) {
			var out string
			err := ctx.CallActivity("hold").Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("hold", func(task.ActivityContext) (any, error) {
			ran.Add(1)
			<-release
			return workflow.DoneOutput, nil
		}))
		require.NoError(t, reg.AddWorkflowN("collider", func(ctx *task.WorkflowContext) (any, error) {
			if err := ctx.WaitForSingleEvent("proceed", time.Hour).Await(nil); err != nil {
				return nil, err
			}
			return "collider-done", nil
		}))
	}
	register(c.workflow.RegistryN(0))

	cl := client.NewTaskHubGrpcClient(c.workflow.DaprN(0).GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, c.workflow.RegistryN(0)))
	c.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, cancelscopeInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("cancelscope-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "cancelscope", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := c.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		assert.Equal(col, int32(cancelscopeInstances), ran.Load())
		n, _ := c.workflow.DaprN(0).ActiveActorCount(col, ctx, activityType)
		assert.Equal(col, cancelscopeInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// A colliding workflow per activity, with the activity's executor key as
	// its instance ID, waiting for an event.
	colliders := make([]api.InstanceID, len(ids))
	for i, id := range ids {
		colliders[i] = api.InstanceID(common.ActivityActorID(string(id), 0))
		_, err := cl.ScheduleNewWorkflow(ctx, "collider", api.WithInstanceID(colliders[i]))
		require.NoError(t, err)
	}
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		for _, id := range colliders {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if assert.NoError(col, err) {
				assert.Equal(col, protos.OrchestrationStatus_ORCHESTRATION_STATUS_RUNNING, meta.GetRuntimeStatus(), id)
			}
		}
	}, time.Second*15, time.Millisecond*50)

	joined := c.workflow.NewDaprd(t,
		daprd.WithAppID(c.appID),
		daprd.WithExecOptions(
			exec.WithEnvVars(t,
				"DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK", "1000000",
				"DAPR_WORKFLOW_TEST_SWEEP_HOLD", cancelscopeHold.String(),
			),
			exec.WithStdout(c.logline.Stdout()),
			exec.WithStderr(c.logline.Stderr()),
		),
	)
	joinedReg := task.NewTaskRegistry()
	register(joinedReg)
	version := c.workflow.PlacementVersion(t, ctx)
	joined.Run(t, ctx)
	t.Cleanup(func() { joined.Cleanup(t) })
	joined.WaitUntilRunning(t, ctx)
	workerCtx, disconnect := context.WithCancel(ctx)
	t.Cleanup(disconnect)
	joinedCl := client.NewTaskHubGrpcClient(joined.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, joinedCl.StartWorkItemListener(workerCtx, joinedReg))
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		assert.Greater(col, c.workflow.PlacementVersion(t, ctx), version)
	}, time.Second*15, time.Millisecond*10)
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		n, _ := c.workflow.DaprN(0).ActiveActorCount(col, ctx, activityType)
		assert.Less(col, n, cancelscopeInstances, "no running activity's key moved off daprd 0")
	}, time.Second*10, time.Millisecond*10)

	// The new daprd's worker disconnects. It keeps its actor types for the
	// hold, and cancels every turn registered meanwhile.
	version = c.workflow.PlacementVersion(t, ctx)
	disconnect()
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		md := joined.GetMetadata(col, ctx)
		if assert.NotNil(col, md) && md.Workflows != nil {
			assert.Zero(col, md.Workflows.ConnectedWorkers)
		}
	}, time.Second*10, time.Millisecond*10)

	const registered = "TEST INJECTION: using the watch-stream fallback for workflow task"
	before := c.logline.Count(registered)
	for _, id := range colliders {
		require.NoError(t, cl.RaiseEvent(ctx, id, "proceed"))
	}
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		assert.Greater(col, c.logline.Count(registered), before,
			"no colliding workflow's turn was registered on the new daprd during the hold")
	}, cancelscopeHold/2, time.Millisecond*10)

	// The hold ends, and the new daprd hands its keys back to daprd 0.
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		assert.Greater(col, c.workflow.PlacementVersion(t, ctx), version)
	}, cancelscopeHold*2, time.Millisecond*50)

	assert.Equal(t, int32(cancelscopeInstances), ran.Load(),
		"an activity ran again: the cancellation of a workflow turn sharing its executor actor cancelled its wait")

	released.Store(true)
	close(release)

	// A turn cancelled during the hold runs again only when the workflow
	// janitor next looks at its workflow, every 20s. A second event starts a
	// new turn on daprd 0 at once, so the test does not wait for the janitor.
	for _, id := range colliders {
		require.NoError(t, cl.RaiseEvent(ctx, id, "proceed"))
	}

	require.EventuallyWithT(t, func(col *assert.CollectT) {
		for _, id := range slices.Concat(ids, colliders) {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if assert.NoError(col, err) {
				assert.True(col, api.WorkflowMetadataIsComplete(meta), id)
			}
		}
	}, time.Second*30, time.Millisecond*250)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue(), id)
	}
	for _, id := range colliders {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
	}
	assert.Equal(t, int32(cancelscopeInstances), ran.Load(),
		"an activity ran again: the cancellation of a workflow turn sharing its executor actor cancelled its wait")
}
