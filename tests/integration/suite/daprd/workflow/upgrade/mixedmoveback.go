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

package upgrade

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	wfupgrade "github.com/dapr/dapr/tests/integration/framework/process/workflow/upgrade"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(mixedmoveback))
}

// mixedmoveback runs a release daprd, daprd 0, beside two daprds of this
// version under WorkflowsClusteredDeployment. Each workflow's first
// generation starts an activity on daprd 2, which keeps running, and its
// second schedules the same task again. Those whose key moved to daprd 0 run
// there, under a waiter of the release, which takes its result only in
// daprd 0's pending map: from a forward, or from the handoff when the key
// moves back. A worker on daprd 1 then moves some of those keys there, where
// daprd 2's first dispatch, still waiting, holds a nudge stream. The second
// results are reported to daprd 1, which writes them as report rows and must
// also keep a copy for the release's waiter, however long, and whatever
// nudge streams are attached. When daprd 1's worker leaves, the keys move
// back to daprd 0 with the copies, and every workflow completes with its
// second result, without the activity running again. Every other workflow's
// second result goes without its completion token, as the JS worker sends it.
// daprd 2's first dispatch then takes it from the row, and the workflow drops
// it as another execution's unless the release daprd hosts the workflow: its
// copy must stay all the same.
type mixedmoveback struct {
	workflow *workflow.Workflow
}

func (m *mixedmoveback) Setup(t *testing.T) []framework.Option {
	// From 1.19.4 the release reads report rows and opens nudge streams, so
	// its dispatches no longer wait on copies.
	legacy := wfupgrade.LegacyDaprd(t, [3]int{1, 19, 0}, [3]int{1, 19, 4})
	appID := uuid.NewString()
	m.workflow = workflow.New(t,
		workflow.WithDaprds(3),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID), daprd.WithExecPath(legacy)),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID)),
		workflow.WithDaprdOptions(2, daprd.WithAppID(appID)),
	)
	return []framework.Option{framework.WithProcesses(m.workflow)}
}

func (m *mixedmoveback) Run(t *testing.T, ctx context.Context) {
	m.workflow.WaitUntilRunning(t, ctx)

	const instances = 72
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})
	var releaseSecondOnce sync.Once
	t.Cleanup(func() {
		close(releaseFirst)
		releaseSecondOnce.Do(func() { close(releaseSecond) })
	})
	var first, second atomic.Int32
	for i := range 3 {
		reg := m.workflow.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("mixedmoveback", func(ctx *task.WorkflowContext) (any, error) {
			var gen int
			if err := ctx.GetInput(&gen); err != nil {
				return nil, err
			}
			if gen == 0 {
				ctx.CallActivity("act", task.WithActivityInput("first"))
				if err := ctx.WaitForSingleEvent("go", -1).Await(nil); err != nil {
					return nil, err
				}
				ctx.ContinueAsNew(1)
				return nil, nil
			}
			var out string
			err := ctx.CallActivity("act", task.WithActivityInput("second")).Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("act", func(ctx task.ActivityContext) (any, error) {
			var in string
			if err := ctx.GetInput(&in); err != nil {
				return nil, err
			}
			if in == "first" {
				first.Add(1)
				<-releaseFirst
				return in, nil
			}
			second.Add(1)
			<-releaseSecond
			return in, nil
		}))
	}

	// Only daprd 2 has a worker: it owns every key and dispatches every first
	// generation's activity.
	cl := m.workflow.BackendClientN(t, ctx, 2)
	ids := make([]api.InstanceID, 0, instances)
	for range instances {
		id, err := cl.ScheduleNewWorkflow(ctx, "mixedmoveback", api.WithInput(0))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, first.Load(), int32(instances))
	}, 20*time.Second, 10*time.Millisecond)

	// A worker on daprd 0, whose results go to daprd 1, moves about half of
	// the keys to daprd 0, where the second generations of those keys run.
	activityType := m.workflow.ActivityActorType(2)
	onDaprd2, _ := m.workflow.DaprN(2).ActiveActorCount(t, ctx, activityType)
	tokenless := make(map[string]bool, instances)
	for i, id := range ids {
		tokenless[string(id)] = i%2 == 0
	}
	route := &workflow.RouteComplete{
		ClientConnInterface: m.workflow.DaprN(0).GRPCConn(t, ctx),
		Other:               m.workflow.DaprN(1).GRPCConn(t, ctx),
		DropTokenIf:         func(r *protos.ActivityResponse) bool { return tokenless[r.GetInstanceId()] },
	}
	require.NoError(t, client.NewTaskHubGrpcClient(route, logger.New(t)).StartWorkItemListener(ctx, m.workflow.RegistryN(0)))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := m.workflow.DaprN(2).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, onDaprd2, "no key has moved to daprd 0 yet")
	}, 20*time.Second, 50*time.Millisecond)

	for _, id := range ids {
		require.NoError(t, cl.RaiseEvent(ctx, id, "go"))
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, second.Load(), int32(instances))
	}, 20*time.Second, 10*time.Millisecond)

	// A worker on daprd 1 moves about a third of the keys there, from daprd 0
	// and daprd 2. For each, daprd 2's first dispatch, which still waits,
	// opens a nudge stream to daprd 1, where nothing else activates the key's
	// executor actor before its result comes: once each moved key has one
	// there, every stream is attached.
	onDaprd0, _ := m.workflow.DaprN(0).ActiveActorCount(t, ctx, activityType)
	onDaprd2, _ = m.workflow.DaprN(2).ActiveActorCount(t, ctx, activityType)
	require.Positive(t, onDaprd0, "no second generation runs on daprd 0")
	require.Equal(t, instances, onDaprd0+onDaprd2)
	worker := m.workflow.ConnectWorkerN(t, ctx, 1, m.workflow.RegistryN(1))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n0, _ := m.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		n2, _ := m.workflow.DaprN(2).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n0, onDaprd0, "no key has moved from daprd 0 yet")
		assert.Less(c, n2, onDaprd2, "no key has moved from daprd 2 yet")
		streams, _ := m.workflow.DaprN(1).ActiveActorCount(c, ctx, m.workflow.ExecutorActorType(1))
		assert.Equal(c, instances-n0-n2, streams, "a moved key has no nudge stream on daprd 1 yet")
	}, 20*time.Second, 50*time.Millisecond)

	// daprd 1 writes the results of the keys that moved from daprd 0 as report
	// rows, which the release does not read: their workflows wait.
	releaseSecondOnce.Do(func() { close(releaseSecond) })
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, m.workflow.DaprN(1).Metrics(c, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:report_row", "task_type:activity"))
	}, 10*time.Second, 100*time.Millisecond)
	var waiting int
	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		if meta.GetRuntimeStatus() != protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED {
			waiting++
		}
	}
	require.Positive(t, waiting, "no workflow waits for a result written as a report row")

	worker.Disconnect(t)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range ids {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if assert.NoError(c, err) {
				assert.Equal(c, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
				assert.Equal(c, `"second"`, meta.GetOutput().GetValue(), id)
			}
		}
	}, 30*time.Second, 200*time.Millisecond)
	assert.Equal(t, int32(instances), second.Load(), "no second activity may run again")
}
