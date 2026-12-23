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

// handedoffcopy moves the keys of an earlier dispatch's result, which
// carries no completion token, to a daprd with no waiter for it and then
// back to the daprd where a later dispatch of its key waits, whose engine
// accepts a result with no token for any dispatch. Each workflow's first
// generation runs its activity on daprd 0, whose worker reports without
// tokens to daprd 1, where about half of the keys moved: daprd 1 pushes those
// results on daprd 0's nudge streams, and writes none of them. An owner keeps
// no copy of a result with no token for which no waiter of an older daprd
// waits, so daprd 1 keeps none, and there is none to hand off. Within the clock skew a dispatch
// allows, the workflows continue as new and schedule the same task again,
// which runs on daprd 1 for the keys there. A worker on daprd 2 moves some of
// those keys from daprd 1, and back when it leaves. No workflow completes
// before its second activity returns, and every one completes with its
// second result, with no activity run again.
type handedoffcopy struct {
	workflow *workflow.Workflow
}

func (h *handedoffcopy) Setup(t *testing.T) []framework.Option {
	h.workflow = workflow.NewClustered(t, 3)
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

	// The moved keys' first results are pushed by daprd 1 on daprd 0's
	// nudge streams. They go out once every moved key's nudge stream is
	// open: a result with no token goes only to the streams attached as it
	// comes.
	activities := h.workflow.ActivityActorType(0)
	before, _ := h.workflow.DaprN(0).ActiveActorCount(t, ctx, activities)
	h.workflow.MoveKeys(t, ctx, 1)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		left, _ := h.workflow.DaprN(0).ActiveActorCount(c, ctx, activities)
		streams, _ := h.workflow.DaprN(1).ActiveActorCount(c, ctx, h.workflow.ExecutorActorType(1))
		assert.Equal(c, before-left, streams, "every moved key's nudge stream is open")
	}, 10*time.Second, 10*time.Millisecond)
	releaseFirstOnce.Do(func() { close(releaseFirst) })
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(instances), route.Answered.Load())
	}, 10*time.Second, 50*time.Millisecond)
	h.workflow.AssertTokenlessPushed(t, ctx, 1)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range ids {
			if row := h.workflow.ReadReportRow(t, ctx, id); row != nil {
				assert.Empty(c, row.Reports, id)
				assert.Empty(c, row.Refusals, id)
			}
		}
	}, 10*time.Second, 100*time.Millisecond, "a first result was written to its row, or its refusal stayed")

	for _, id := range ids {
		require.NoError(t, cl.RaiseEvent(ctx, id, "go"))
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, second.Load(), int32(instances))
	}, 20*time.Second, 10*time.Millisecond)

	// No key on daprd 1 keeps a copy there: its executor actor, which only a
	// copy would keep active, deactivates. The later dispatches wait locally.
	activityType := h.workflow.ActivityActorType(1)
	executorType := h.workflow.ExecutorActorType(1)
	onDaprd1, _ := h.workflow.DaprN(1).ActiveActorCount(t, ctx, activityType)
	require.Positive(t, onDaprd1, "no second generation runs on daprd 1")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		copies, _ := h.workflow.DaprN(1).ActiveActorCount(c, ctx, executorType)
		assert.Zero(c, copies, "a key on daprd 1 keeps a copy there")
	}, 10*time.Second, 50*time.Millisecond)

	// A worker on daprd 2 moves some keys there from daprd 1, and back when
	// it leaves.
	worker := h.workflow.ConnectWorkerN(t, ctx, 2, h.workflow.RegistryN(2))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := h.workflow.DaprN(1).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, onDaprd1, "no key has moved from daprd 1 yet")
	}, 20*time.Second, 50*time.Millisecond)
	worker.Disconnect(t)

	// No workflow may complete before its second activity returns.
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
