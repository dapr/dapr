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
	"os"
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
	suite.Register(new(ackhandoff))
}

// ackhandoff moves the executor keys of running activities to a new daprd,
// as ackcut does, so daprd 0 receives their results on watch streams there.
// Its acknowledgements are held back (DAPR_WORKFLOW_TEST_ACK_GATE) while the
// new daprd's worker disconnects: the keys return to daprd 0, and the new
// daprd hands the results it still holds to their executor actors there.
// The acknowledgements then reach daprd 0 and must settle those copies. An
// executor actor that keeps one stays active for good, and serves it to the
// next wait of its key.
type ackhandoff struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
	joined   *logline.LogLine
	gate     string
	appID    string
}

const ackhandoffInstances = 24

func (a *ackhandoff) Setup(t *testing.T) []framework.Option {
	a.appID = uuid.NewString()
	a.gate = filepath.Join(t.TempDir(), "open")
	a.logline = logline.New(t, logline.WithCaptureAll())
	a.joined = logline.New(t, logline.WithCaptureAll())
	a.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(a.appID),
			daprd.WithExecOptions(
				// A result that reaches its key's owner before the watch
				// stream does also parks a copy on the task's key in the
				// other format, which nothing takes here. The waiter's
				// acknowledgement of the result drops that copy too.
				exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ACK_GATE", a.gate),
				exec.WithStdout(a.logline.Stdout()),
				exec.WithStderr(a.logline.Stderr()),
			),
		),
		workflow.WithDaprdOptions(1, daprd.WithAppID(a.appID)),
	)

	return []framework.Option{
		framework.WithProcesses(a.logline, a.joined, a.workflow),
	}
}

func (a *ackhandoff) Run(t *testing.T, ctx context.Context) {
	a.workflow.WaitUntilRunning(t, ctx)

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var started atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("ackhandoff", func(ctx *task.WorkflowContext) (any, error) {
			var out string
			err := ctx.CallActivity("hold").Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("hold", func(task.ActivityContext) (any, error) {
			started.Add(1)
			<-release
			return workflow.DoneOutput, nil
		}))
	}
	register(a.workflow.RegistryN(0))

	// Only daprd 0 has a worker, so it dispatches every activity. The
	// worker's CompleteActivityTask calls go to daprd 1, which forwards each
	// result to the executor actor at its key's owner.
	cl := client.NewTaskHubGrpcClient(fgrpc.RouteMethod(
		a.workflow.DaprN(0).GRPCConn(t, ctx),
		protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName,
		a.workflow.DaprN(1).GRPCConn(t, ctx),
	), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, a.workflow.RegistryN(0)))
	a.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, ackhandoffInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("ackhandoff-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "ackhandoff", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := a.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(ackhandoffInstances), started.Load())
		n, _ := a.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, ackhandoffInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// A new daprd of the app joins with a worker and takes about half of the
	// keys.
	joined := a.workflow.NewDaprd(t,
		daprd.WithAppID(a.appID),
		daprd.WithExecOptions(
			exec.WithStdout(a.joined.Stdout()),
			exec.WithStderr(a.joined.Stderr()),
		),
	)
	joinedReg := task.NewTaskRegistry()
	register(joinedReg)
	version := a.workflow.PlacementVersion(t, ctx)
	joined.Run(t, ctx)
	t.Cleanup(func() { joined.Cleanup(t) })
	joined.WaitUntilRunning(t, ctx)
	workerCtx, disconnect := context.WithCancel(ctx)
	t.Cleanup(disconnect)
	joinedCl := client.NewTaskHubGrpcClient(joined.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, joinedCl.StartWorkItemListener(workerCtx, joinedReg))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Greater(c, a.workflow.PlacementVersion(t, ctx), version)
	}, time.Second*15, time.Millisecond*10)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := a.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, ackhandoffInstances, "no running activity's key moved off daprd 0")
	}, time.Second*10, time.Millisecond*10)

	// The activities finish. The results of the moved keys park on the new
	// daprd's executor actors, which send them to daprd 0's watch streams
	// and keep them until acknowledged.
	released.Store(true)
	close(release)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range ids {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if assert.NoError(c, err) {
				assert.Equal(c, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
			}
		}
	}, time.Second*15, time.Millisecond*100)
	// The new daprd's worker disconnects. The keys return to daprd 0, and the
	// new daprd's executor actors retire and hand it the results they hold.
	// Each acknowledgement is held in a goroutine of its own, so its log
	// line can come after the workflow completed: both counts are read
	// again until they agree. A result that parked before its watch stream
	// came has a twin on the task's key in the other format, which moves
	// with its key too: only the handoffs from the tasks' own keys, which
	// end in "::0", are counted.
	disconnect()
	var held int
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		held = a.logline.Count("TEST INJECTION: holding the acknowledgement of the activity completion")
		assert.Positive(c, held, "no result reached daprd 0 on a watch stream")
		assert.Equal(c, held, a.joined.Count("::0': handed off a parked completion to the owner of its key"))
	}, time.Second*15, time.Millisecond*10)
	assert.Zero(t, a.joined.Count("failed to hand off a parked"))
	executorType := a.workflow.ExecutorActorType(0)
	n, _ := a.workflow.DaprN(0).ActiveActorCount(t, ctx, executorType)
	require.GreaterOrEqual(t, n, held, "the handed-off results are not on daprd 0's executor actors")

	require.NoError(t, os.WriteFile(a.gate, nil, 0o600))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := a.workflow.DaprN(0).ActiveActorCount(c, ctx, executorType)
		assert.Zero(c, n, "executor actors on daprd 0 still hold results whose watchers acknowledged them, or their twins")
	}, time.Second*10, time.Millisecond*10)
}
