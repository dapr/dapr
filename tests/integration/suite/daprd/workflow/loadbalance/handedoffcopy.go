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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(handedoffcopy))
}

// handedoffcopy has the copy an owner keeps of an earlier dispatch's result,
// which carries no completion token, handed off with its retiring actor,
// first to a daprd with no waiter for it and then to the daprd where a later
// dispatch of its key waits, whose engine accepts a result with no token for
// any dispatch. Each workflow's first generation runs its activity on daprd 0,
// whose worker reports without tokens to daprd 1, where about half of the
// keys moved: daprd 1 writes those results as rows, which daprd 0 takes, and
// keeps their copies. More than the clock skew a dispatch allows (shortened
// here) later,
// the workflows continue as new and schedule the same task again, which runs
// on daprd 1 for the keys there. A worker on daprd 2 moves some of those keys
// from daprd 1, whose actors hand their copies to daprd 2, which writes them as
// rows again; when it leaves, the keys move back and the copies are handed to
// daprd 1. Each copy keeps the time its result was received, so neither the
// row nor the waiter gives it to the later dispatch: no workflow completes
// before its second activity returns, and every one completes with its second
// result.
type handedoffcopy struct {
	workflow *workflow.Workflow
}

const handedOffSkew = 2 * time.Second

func (h *handedoffcopy) Setup(t *testing.T) []framework.Option {
	h.workflow = workflow.NewClustered(t, 3, daprd.WithExecOptions(
		exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ROW_CLOCK_SKEW", handedOffSkew.String()),
	))
	return []framework.Option{framework.WithProcesses(h.workflow)}
}

func (h *handedoffcopy) Run(t *testing.T, ctx context.Context) {
	h.workflow.WaitUntilRunning(t, ctx)

	// Enough that a joining daprd takes some of daprd 1's keys: it takes about
	// a third of them, with no guarantee for any one key.
	const instances = 72
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})
	var releaseFirstOnce, releaseSecondOnce sync.Once
	t.Cleanup(func() {
		releaseFirstOnce.Do(func() { close(releaseFirst) })
		releaseSecondOnce.Do(func() { close(releaseSecond) })
	})
	var first, second atomic.Int32
	for i := range 3 {
		reg := h.workflow.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("handedoffcopy", func(ctx *task.WorkflowContext) (any, error) {
			var gen int
			if err := ctx.GetInput(&gen); err != nil {
				return nil, err
			}
			var out string
			if gen == 0 {
				if err := ctx.CallActivity("act", task.WithActivityInput(firstInput)).Await(&out); err != nil {
					return nil, err
				}
				if err := ctx.WaitForSingleEvent("go", -1).Await(nil); err != nil {
					return nil, err
				}
				ctx.ContinueAsNew(1)
				return nil, nil
			}
			err := ctx.CallActivity("act", task.WithActivityInput(secondInput)).Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("act", func(ctx task.ActivityContext) (any, error) {
			var in string
			if err := ctx.GetInput(&in); err != nil {
				return nil, err
			}
			if in == firstInput {
				first.Add(1)
				<-releaseFirst
				return in, nil
			}
			second.Add(1)
			<-releaseSecond
			return in, nil
		}))
	}

	// Only daprd 0 has a worker, which reports without tokens to daprd 1.
	route := &workflow.RouteComplete{
		ClientConnInterface: h.workflow.DaprN(0).GRPCConn(t, ctx),
		Other:               h.workflow.DaprN(1).GRPCConn(t, ctx),
		DropToken:           true,
	}
	cl := client.NewTaskHubGrpcClient(route, logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, h.workflow.RegistryN(0)))
	h.workflow.WaitForExactlyConnectedWorkersN(t, ctx, 0, 1)
	ids := make([]api.InstanceID, 0, instances)
	for range instances {
		id, err := cl.ScheduleNewWorkflow(ctx, "handedoffcopy", api.WithInput(0))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, first.Load(), int32(instances))
	}, 20*time.Second, 10*time.Millisecond)

	// The moved keys' first results are written as rows on daprd 1, which
	// daprd 0 takes, and daprd 1 keeps their copies.
	h.workflow.MoveKeys(t, ctx, 1)
	releaseFirstOnce.Do(func() { close(releaseFirst) })
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(instances), route.Answered.Load())
	}, 10*time.Second, 50*time.Millisecond)
	h.workflow.AssertReportRows(t, ctx, 1)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range ids {
			if row := h.workflow.ReadReportRow(t, ctx, id); row != nil {
				assert.Empty(c, row.Reports, id)
			}
		}
	}, 10*time.Second, 100*time.Millisecond, "a first result was not taken from its row")

	// The later dispatches come more than the clock skew they allow after
	// the first results were received.
	time.Sleep(handedOffSkew + time.Second)
	for _, id := range ids {
		require.NoError(t, cl.RaiseEvent(ctx, id, "go"))
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, second.Load(), int32(instances))
	}, 20*time.Second, 10*time.Millisecond)

	// Each key on daprd 1 has its copy there, in its executor actor, which
	// is all that activates one there: the later dispatches wait locally.
	activityType := h.workflow.ActivityActorType(1)
	executorType := h.workflow.ExecutorActorType(1)
	onDaprd1, _ := h.workflow.DaprN(1).ActiveActorCount(t, ctx, activityType)
	require.Positive(t, onDaprd1, "no second generation runs on daprd 1")
	copies, _ := h.workflow.DaprN(1).ActiveActorCount(t, ctx, executorType)
	require.Equal(t, onDaprd1, copies, "a key on daprd 1 keeps no copy there")

	// A worker on daprd 2 moves some keys there from daprd 1. The executor
	// actor of each such key retires on daprd 1, which hands its copy to
	// daprd 2; daprd 2's own count cannot tell, as a key's nudge stream
	// activates the same actor there.
	worker := h.workflow.ConnectWorkerN(t, ctx, 2, h.workflow.RegistryN(2))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := h.workflow.DaprN(1).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, onDaprd1, "no key has moved from daprd 1 yet")
		held, _ := h.workflow.DaprN(1).ActiveActorCount(c, ctx, executorType)
		assert.Equal(c, n, held, "a key that left daprd 1 has not handed its copy off")
	}, 20*time.Second, 50*time.Millisecond)

	// When it leaves, daprd 2's actors hand the copies on to the owners the
	// keys move back to.
	worker.Disconnect(t)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		held, _ := h.workflow.DaprN(2).ActiveActorCount(c, ctx, h.workflow.ExecutorActorType(2))
		assert.Zero(c, held)
	}, 20*time.Second, 50*time.Millisecond)

	// The copies reach daprd 1, where the later dispatches wait, once the
	// keys resolve there, which takes moments: no workflow may complete
	// before its second activity returns.
	require.Never(t, func() bool {
		for _, id := range ids {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if err == nil && meta.GetRuntimeStatus() == protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED {
				return true
			}
		}
		return false
	}, 5*time.Second, 250*time.Millisecond, "a workflow completed before its second activity returned")

	releaseSecondOnce.Do(func() { close(releaseSecond) })
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range ids {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if assert.NoError(c, err) {
				assert.Equal(c, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
				assert.Equal(c, `"second"`, meta.GetOutput().GetValue(), id)
			}
		}
	}, 20*time.Second, 200*time.Millisecond)
	assert.Equal(t, int32(instances), second.Load(), "no second activity may run again")
}
