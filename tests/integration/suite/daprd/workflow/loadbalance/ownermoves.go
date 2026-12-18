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
	suite.Register(new(ownermoves))
}

// ownermoves keeps the results of running activities on the executor actors
// of two joined daprds, then moves their keys back and forth while the
// waiting daprd holds its activity watch streams back
// (DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE). Each joined daprd in turn loses
// its worker and gets it back, so a result can move four times. The executor
// actor at a key's owner fails the report's call when it retires, so the
// daprd the worker reported to (daprd 1) sends the result again to the key's
// new owner: the other joined daprd, or the waiting daprd, which takes it. The
// retiring actor hands the result off there too, and the two copies meet by
// delivery ID. The waiting daprd keeps its worker, so a lost result would
// leave its workflow stuck: nothing else settles the wait. After every move
// each result must be taken or kept by a daprd that hosts its key, and every
// workflow must complete with each activity run once.
type ownermoves struct {
	workflow *workflow.Workflow
	reporter *logline.LogLine
	gate     string
	appID    string
}

const (
	ownermovesInstances = 24
	ownermovesJoined    = 2
)

func (o *ownermoves) Setup(t *testing.T) []framework.Option {
	o.appID = uuid.NewString()
	o.gate = filepath.Join(t.TempDir(), "open")
	o.reporter = logline.New(t, logline.WithCaptureAll())
	o.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(o.appID),
			daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE", o.gate)),
		),
		workflow.WithDaprdOptions(1,
			daprd.WithAppID(o.appID),
			daprd.WithExecOptions(
				exec.WithStdout(o.reporter.Stdout()),
				exec.WithStderr(o.reporter.Stderr()),
			),
		),
	)

	return []framework.Option{
		framework.WithProcesses(o.reporter, o.workflow),
	}
}

func (o *ownermoves) Run(t *testing.T, ctx context.Context) {
	o.workflow.WaitUntilRunning(t, ctx)

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var ran atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("ownermoves", func(ctx *task.WorkflowContext) (any, error) {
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
	register(o.workflow.RegistryN(0))

	// Only daprd 0 has a worker, so it dispatches every activity. The
	// worker's CompleteActivityTask calls go to daprd 1, which sends each
	// result to the executor actor at its key's owner.
	cl := client.NewTaskHubGrpcClient(fgrpc.RouteMethod(
		o.workflow.DaprN(0).GRPCConn(t, ctx),
		protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName,
		o.workflow.DaprN(1).GRPCConn(t, ctx),
	), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, o.workflow.RegistryN(0)))
	o.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, ownermovesInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("ownermoves-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "ownermoves", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := o.workflow.ActivityActorType(0)
	executorType := "dapr.internal.default." + o.appID + ".executor"
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(ownermovesInstances), ran.Load())
		n, _ := o.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, ownermovesInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// Two daprds join, each with a worker the test can disconnect.
	var joined [ownermovesJoined]*daprd.Daprd
	var regs [ownermovesJoined]*task.TaskRegistry
	var disconnects [ownermovesJoined]context.CancelFunc
	connect := func(i int) {
		wctx, cancel := context.WithCancel(ctx)
		disconnects[i] = cancel
		jcl := client.NewTaskHubGrpcClient(joined[i].GRPCConn(t, ctx), logger.New(t))
		require.NoError(t, jcl.StartWorkItemListener(wctx, regs[i]))
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, hosted := joined[i].ActiveActorCount(c, ctx, executorType)
			assert.True(c, hosted)
		}, time.Second*15, time.Millisecond*10)
	}
	for i := range joined {
		joined[i] = o.workflow.NewDaprd(t, daprd.WithAppID(o.appID))
		regs[i] = task.NewTaskRegistry()
		register(regs[i])
		joined[i].Run(t, ctx)
		t.Cleanup(func() { joined[i].Cleanup(t) })
		joined[i].WaitUntilRunning(t, ctx)
		connect(i)
	}
	t.Cleanup(func() {
		for _, d := range disconnects {
			d()
		}
	})
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := o.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, ownermovesInstances, "no running activity's key moved off daprd 0")
	}, time.Second*15, time.Millisecond*10)

	// taken counts the results a waiter took: the reporter's call for each
	// is answered once, and the route metric counts it then. kept counts
	// the results kept on the joined daprds' executor actors, one actor per
	// result while the waiting daprd does not watch.
	taken := func(c assert.TestingT) int {
		return int(o.workflow.DaprN(1).Metrics(c, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:complete_actor", "task_type:activity"))
	}
	kept := func(c *assert.CollectT) int {
		var n int
		for i := range joined {
			k, _ := joined[i].ActiveActorCount(c, ctx, executorType)
			n += k
		}
		return n
	}
	settled := func(what string) {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.GreaterOrEqual(c, taken(c)+kept(c), ownermovesInstances, what)
		}, time.Second*15, time.Millisecond*10)
	}

	// The activities finish, and daprd 1 sends every result to the executor
	// actor at its key's owner. The waiting daprd takes those of the keys it
	// owns, and the joined daprds keep the others.
	released.Store(true)
	close(release)
	settled("a result was neither taken nor kept after the activities finished")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, kept(c), "no result was kept on a joined daprd")
	}, time.Second*5, time.Millisecond*10)

	// Each joined daprd loses its worker, so its keys move to the other
	// joined daprd or to daprd 0, and gets it back, so they return.
	for i := range joined {
		disconnects[i]()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, hosted := joined[i].ActiveActorCount(c, ctx, executorType)
			assert.False(c, hosted)
		}, time.Second*15, time.Millisecond*10)
		settled("a result was lost when the daprd that kept it lost its worker")
		connect(i)
		settled("a result was lost when its key moved back")
	}
	assert.Positive(t, o.reporter.Count("completion not delivered to executor key"),
		"daprd 1 sent no result again")

	// The waiting daprd watches the keys' owners now.
	require.NoError(t, os.WriteFile(o.gate, nil, 0o600))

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
		assert.Empty(c, stalled, "workflows stalled after their kept result's key moved many times")
	}, time.Second*10, time.Millisecond*100)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue(), id)
	}
	assert.Equal(t, int32(ownermovesInstances), ran.Load(), "an activity ran again")
	// A report whose call ended while its key moved can leave two copies of
	// its result: the one its owner handed off and the one daprd 1 sent
	// again. When the key moves between their arrivals they land on
	// different daprds, the waiter takes one, and the other's call is
	// answered at ParkTimeout, after this test ends. So not every report
	// need be answered yet, and none twice.
	assert.LessOrEqual(t, taken(t), ownermovesInstances, "a report was answered twice")
}
