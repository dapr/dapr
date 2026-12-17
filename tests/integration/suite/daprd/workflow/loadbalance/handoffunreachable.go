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
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	fgrpc "github.com/dapr/dapr/tests/integration/framework/grpc"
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
	suite.Register(new(handoffunreachable))
}

// handoffunreachable parks the results of running activities on the executor
// actors of a daprd that then loses its worker, so it hands them off to the
// new owner of their keys: the daprd that waits for them, whose worker stays
// connected. Each handoff call fails for longer than 10s, as when the new
// owner cannot be reached (DAPR_WORKFLOW_TEST_HANDOFF_UNREACHABLE on the
// retiring daprd). A handoff must keep trying until the owner answers:
// nothing else settles a wait whose worker is still connected, so a dropped
// result would leave its workflow stuck.
type handoffunreachable struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
	appID    string
}

const (
	handoffunreachableInstances = 24
	// handoffunreachableFor is just over the 10s a handoff had before it
	// got a window.
	handoffunreachableFor = 11 * time.Second
)

func (h *handoffunreachable) Setup(t *testing.T) []framework.Option {
	h.appID = uuid.NewString()
	h.logline = logline.New(t, logline.WithCaptureAll())
	h.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(h.appID),
			// The waiting daprd never watches a moved key: the results come
			// back to it by handoff.
			daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE", filepath.Join(t.TempDir(), "never"))),
		),
		workflow.WithDaprdOptions(1, daprd.WithAppID(h.appID)),
	)

	return []framework.Option{
		framework.WithProcesses(h.logline, h.workflow),
	}
}

func (h *handoffunreachable) Run(t *testing.T, ctx context.Context) {
	h.workflow.WaitUntilRunning(t, ctx)

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var ran atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("handoffunreachable", func(ctx *task.WorkflowContext) (any, error) {
			var out string
			err := ctx.CallActivity("hold").Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("hold", func(task.ActivityContext) (any, error) {
			ran.Add(1)
			<-release
			return workflow.DoneOutput, nil
		}))
	}
	register(h.workflow.RegistryN(0))

	// Only daprd 0 has a worker, so it dispatches every activity. The
	// worker's CompleteActivityTask calls go to daprd 1, which forwards each
	// result to the executor actor at its key's owner.
	cl := client.NewTaskHubGrpcClient(fgrpc.RouteMethod(
		h.workflow.DaprN(0).GRPCConn(t, ctx),
		protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName,
		h.workflow.DaprN(1).GRPCConn(t, ctx),
	), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, h.workflow.RegistryN(0)))
	h.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, handoffunreachableInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("handoffunreachable-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "handoffunreachable", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := h.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(handoffunreachableInstances), ran.Load())
		n, _ := h.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, handoffunreachableInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// A daprd with a worker of its own joins and takes about half of the
	// keys.
	joined := h.workflow.NewDaprd(t,
		daprd.WithAppID(h.appID),
		daprd.WithExecOptions(
			exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_HANDOFF_UNREACHABLE", handoffunreachableFor.String()),
			exec.WithStdout(h.logline.Stdout()),
			exec.WithStderr(h.logline.Stderr()),
		),
	)
	joinedReg := task.NewTaskRegistry()
	register(joinedReg)
	joined.Run(t, ctx)
	t.Cleanup(func() { joined.Cleanup(t) })
	joined.WaitUntilRunning(t, ctx)
	workerCtx, disconnect := context.WithCancel(ctx)
	t.Cleanup(disconnect)
	joinedCl := client.NewTaskHubGrpcClient(joined.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, joinedCl.StartWorkItemListener(workerCtx, joinedReg))
	var moved int
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := h.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		moved = handoffunreachableInstances - n
		assert.Positive(c, moved, "no running activity's key moved off daprd 0")
	}, time.Second*15, time.Millisecond*10)

	// The activities finish, and daprd 1 forwards every result to the
	// executor actor at its key's owner: the results of the moved keys park
	// on the new daprd's executor actors. The route metric counts a result
	// once the executor actor took it.
	released.Store(true)
	close(release)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, float64(handoffunreachableInstances), h.workflow.DaprN(1).Metrics(c, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:complete_actor", "task_type:activity"), 0)
	}, time.Second*15, time.Millisecond*10)

	// The new daprd loses its worker and its executor actor type, and hands
	// the parked results off to daprd 0, unreachable for longer than 10s.
	disconnect()
	executorType := "dapr.internal.default." + h.appID + ".executor"
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, hosted := joined.ActiveActorCount(c, ctx, executorType)
		assert.False(c, hosted)
	}, time.Second*15, time.Millisecond*10)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, h.logline.Count("TEST INJECTION: the owner of executor key"))
	}, time.Second*5, time.Millisecond*10, "no handoff was held back")

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var stalled []string
		for _, id := range ids {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if !assert.NoError(c, err) {
				return
			}
			if !api.WorkflowMetadataIsComplete(meta) {
				stalled = append(stalled, string(id))
			}
		}
		assert.Empty(c, stalled, "workflows stalled after a handoff of their result could not reach the new owner for longer than 10s")
	}, handoffunreachableFor*2, time.Millisecond*250)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue(), id)
	}
	assert.Equal(t, int32(handoffunreachableInstances), ran.Load(), "an activity ran again")
	assert.Zero(t, h.logline.Count("failed to hand off a parked"), "a handoff gave up")
}
