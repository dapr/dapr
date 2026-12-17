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
	suite.Register(new(ackretry))
}

// ackretry moves the executor keys of running activities to a new daprd, as
// ackcut does, so daprd 0 receives their results on watch streams there, and
// the new daprd's executor actors keep them until acknowledged. daprd 0
// holds the acknowledgements back (DAPR_WORKFLOW_TEST_ACK_GATE) until the
// test saw the results kept, and then every attempt to acknowledge fails for
// 3s (DAPR_WORKFLOW_TEST_ACK_UNREACHABLE). The acknowledgements must still
// arrive, and the executor actors that kept the results go idle. One that
// never gets its acknowledgement keeps its result, and stays active, until
// its key moves.
type ackretry struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
	appID    string
	gate     string
}

const (
	ackretryInstances   = 24
	ackretryUnreachable = 3 * time.Second
)

func (a *ackretry) Setup(t *testing.T) []framework.Option {
	a.appID = uuid.NewString()
	a.gate = filepath.Join(t.TempDir(), "open")
	a.logline = logline.New(t, logline.WithCaptureAll())
	a.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(a.appID),
			daprd.WithExecOptions(
				exec.WithEnvVars(t,
					"DAPR_WORKFLOW_TEST_ACK_GATE", a.gate,
					"DAPR_WORKFLOW_TEST_ACK_UNREACHABLE", ackretryUnreachable.String(),
				),
				exec.WithStdout(a.logline.Stdout()),
				exec.WithStderr(a.logline.Stderr()),
			),
		),
		workflow.WithDaprdOptions(1, daprd.WithAppID(a.appID)),
	)

	return []framework.Option{
		framework.WithProcesses(a.logline, a.workflow),
	}
}

func (a *ackretry) Run(t *testing.T, ctx context.Context) {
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
		require.NoError(t, reg.AddWorkflowN("ackretry", func(ctx *task.WorkflowContext) (any, error) {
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

	ids := make([]api.InstanceID, ackretryInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("ackretry-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "ackretry", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := a.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(ackretryInstances), started.Load())
		n, _ := a.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, ackretryInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// A new daprd of the app joins with a worker and takes about half of the
	// keys.
	// A result that reaches its key's owner before the watch stream does
	// also parks a copy on the task's key in the other format, which nothing
	// takes here. The copy's actor goes idle when the shortened park window
	// ends.
	joined := a.workflow.NewDaprd(t,
		daprd.WithAppID(a.appID),
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_SIBLING_PARK_WINDOW", "1s")),
	)
	joinedReg := task.NewTaskRegistry()
	register(joinedReg)
	version := a.workflow.PlacementVersion(t, ctx)
	joined.Run(t, ctx)
	t.Cleanup(func() { joined.Cleanup(t) })
	joined.WaitUntilRunning(t, ctx)
	joinedCl := client.NewTaskHubGrpcClient(joined.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, joinedCl.StartWorkItemListener(ctx, joinedReg))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Greater(c, a.workflow.PlacementVersion(t, ctx), version)
	}, time.Second*15, time.Millisecond*10)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := a.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, ackretryInstances, "no running activity's key moved off daprd 0")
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
	executorType := a.workflow.ExecutorActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		held := a.logline.Count("TEST INJECTION: holding the acknowledgement of the activity completion")
		assert.Positive(c, held, "no result reached daprd 0 on a watch stream")
		n, _ := joined.ActiveActorCount(c, ctx, executorType)
		assert.GreaterOrEqual(c, n, held, "the results are not kept on the new daprd's executor actors")
	}, time.Second*10, time.Millisecond*10)

	// The acknowledgements arrive once they stop failing, and the executor
	// actors that kept the results go idle.
	require.NoError(t, os.WriteFile(a.gate, nil, 0o600))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, a.logline.Count("TEST INJECTION: the acknowledgement of the activity completion"), "no acknowledgement failed")
		n, _ := joined.ActiveActorCount(c, ctx, executorType)
		assert.Zero(c, n, "executor actors still keep results whose acknowledgements failed")
	}, ackretryUnreachable+time.Second*10, time.Millisecond*100)
}
