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
	"regexp"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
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
	suite.Register(new(handoffmoves))
}

// handoffmoves parks the results of running activities on the executor actors
// of two joined daprds, then moves their keys back and forth while the
// waiting daprd holds its activity watch streams back
// (DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE). Each joined daprd loses its worker
// and gets it back three times: the results parked there move to the other
// joined daprd, or to the waiting daprd, which takes them, and return. A
// result that stays off the waiting daprd moves six times. The waiting daprd
// keeps its worker, so a dropped result would leave its workflow stuck:
// nothing else settles the wait. Every parked result must move each time its
// daprd leaves, and every workflow must complete.
type handoffmoves struct {
	workflow *workflow.Workflow
	logs     [handoffmovesJoined]*logline.LogLine
	gate     string
	appID    string
}

const (
	handoffmovesInstances = 24
	handoffmovesJoined    = 2
	handoffmovesCycles    = 3
)

func (h *handoffmoves) Setup(t *testing.T) []framework.Option {
	h.appID = uuid.NewString()
	h.gate = filepath.Join(t.TempDir(), "open")
	for i := range h.logs {
		h.logs[i] = logline.New(t, logline.WithCaptureAll())
	}
	h.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(h.appID),
			daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE", h.gate)),
		),
		workflow.WithDaprdOptions(1, daprd.WithAppID(h.appID)),
	)

	return []framework.Option{
		framework.WithProcesses(h.logs[0], h.logs[1], h.workflow),
	}
}

func (h *handoffmoves) Run(t *testing.T, ctx context.Context) {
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
		require.NoError(t, reg.AddWorkflowN("handoffmoves", func(ctx *task.WorkflowContext) (any, error) {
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

	ids := make([]api.InstanceID, handoffmovesInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("handoffmoves-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "handoffmoves", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := h.workflow.ActivityActorType(0)
	executorType := "dapr.internal.default." + h.appID + ".executor"
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(handoffmovesInstances), ran.Load())
		n, _ := h.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, handoffmovesInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// Two daprds join, each with a worker the test can disconnect.
	var joined [handoffmovesJoined]*daprd.Daprd
	var regs [handoffmovesJoined]*task.TaskRegistry
	var disconnects [handoffmovesJoined]context.CancelFunc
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
		joined[i] = h.workflow.NewDaprd(t,
			daprd.WithAppID(h.appID),
			daprd.WithExecOptions(
				exec.WithStdout(h.logs[i].Stdout()),
				exec.WithStderr(h.logs[i].Stderr()),
			),
		)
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
		n, _ := h.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, handoffmovesInstances, "no running activity's key moved off daprd 0")
	}, time.Second*15, time.Millisecond*10)

	// The activities finish, and daprd 1 forwards every result to the
	// executor actor at its key's owner: the results of the moved keys park
	// on the joined daprds' executor actors. The route metric counts a
	// result once the executor actor took it.
	released.Store(true)
	close(release)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, float64(handoffmovesInstances), h.workflow.DaprN(1).Metrics(c, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:complete_actor", "task_type:activity"), 0)
	}, time.Second*15, time.Millisecond*10)

	// A daprd halts the executor actors whose keys move away, which hands
	// their parked results off, before it acknowledges a placement update,
	// and a round completes only once every daprd has acknowledged it. So
	// once the other joined daprd completes the round of a change, every
	// result that the change moves has started its handoff.
	const (
		handedOff = "handed off a parked completion to the owner of its key"
		failed    = "failed to hand off a parked"
		// A round's completion, as a daprd logs it when the placement
		// service serves placement, and when the scheduler does.
		roundDone   = "Dissemination complete for version"
		roundDoneV2 = "Dissemination round seq="
	)
	handingOff := regexp.MustCompile(`handing off (\d+) parked result\(s\)`)
	announced := func(i int) int {
		var n int
		for _, m := range handingOff.FindAllSubmatch(h.logs[i].StdoutBuffer(), -1) {
			c, err := strconv.Atoi(string(m[1]))
			require.NoError(t, err)
			n += c
		}
		return n
	}
	rounds := func(o int) int {
		return h.logs[o].Count(roundDone) + h.logs[o].Count(roundDoneV2)
	}
	round := func(o int, change func()) {
		before := rounds(o)
		change()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Greater(c, rounds(o), before)
		}, time.Second*15, time.Millisecond*10)
	}
	settled := func(i int) {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Equal(c, announced(i), h.logs[i].Count(handedOff)+h.logs[i].Count(failed))
		}, time.Second*15, time.Millisecond*10)
	}

	// Each joined daprd loses its worker, so its keys move to the other
	// joined daprd or to daprd 0, and gets it back, so they return.
	for range handoffmovesCycles {
		for i := range joined {
			o := 1 - i
			round(o, disconnects[i])
			settled(i)
			round(o, func() { connect(i) })
			settled(o)
		}
	}
	assert.Zero(t, logline.CountAll(failed, h.logs[:]...), "a handoff gave up")

	// The waiting daprd watches the keys' owners now.
	require.NoError(t, os.WriteFile(h.gate, nil, 0o600))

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
		assert.Empty(c, stalled, "workflows stalled after their parked result's key moved many times")
	}, time.Second*10, time.Millisecond*100)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue(), id)
	}
	assert.Equal(t, int32(handoffmovesInstances), ran.Load(), "an activity ran again")

	// At least one result moved more than four times.
	var most int
	for _, id := range ids {
		key := "Executor actor '" + common.ActivityActorID(string(id), 0) + "': " + handedOff
		most = max(most, h.logs[0].Count(key)+h.logs[1].Count(key))
	}
	assert.Greater(t, most, 4, "no parked result moved more than four times")
}
