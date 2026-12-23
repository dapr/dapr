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

package workflow

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

// MovedActivities runs workflows named "moved" of one blocking activity
// whose worker streams from daprd 0 and reports through a RouteComplete.
type MovedActivities struct {
	output      string
	ran         atomic.Int32
	release     chan struct{}
	releaseOnce sync.Once
	client      *client.TaskHubGrpcClient
	ids         []api.InstanceID
}

// StartMovedActivities registers the workflow on every daprd, connects a
// worker to daprd 0 whose calls go through route, starts instances
// workflows, and waits until each activity runs. Only daprd 0 has a worker,
// so it dispatches every activity and owns every key.
func (w *Workflow) StartMovedActivities(t *testing.T, ctx context.Context, route *RouteComplete, instances int32) *MovedActivities {
	t.Helper()
	return w.StartMovedActivitiesOutput(t, ctx, route, instances, "done")
}

// StartMovedActivitiesOutput is StartMovedActivities with activities that
// return output.
func (w *Workflow) StartMovedActivitiesOutput(t *testing.T, ctx context.Context, route *RouteComplete, instances int32, output string) *MovedActivities {
	t.Helper()
	m := &MovedActivities{output: output, release: make(chan struct{})}
	t.Cleanup(m.Release)
	for i := range w.daprds {
		reg := w.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("moved", func(ctx *task.WorkflowContext) (any, error) {
			var out string
			err := ctx.CallActivity("act").Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("act", func(task.ActivityContext) (any, error) {
			m.ran.Add(1)
			<-m.release
			return m.output, nil
		}))
	}

	route.ClientConnInterface = w.DaprN(0).GRPCConn(t, ctx)
	m.client = client.NewTaskHubGrpcClient(route, logger.New(t))
	require.NoError(t, m.client.StartWorkItemListener(ctx, w.RegistryN(0)))
	w.WaitForExactlyConnectedWorkersN(t, ctx, 0, 1)

	for range instances {
		id, err := m.client.ScheduleNewWorkflow(ctx, "moved")
		require.NoError(t, err)
		m.ids = append(m.ids, id)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, m.ran.Load(), instances)
	}, 20*time.Second, 10*time.Millisecond)
	return m
}

// Release lets every activity, running and to come, return.
func (m *MovedActivities) Release() {
	m.releaseOnce.Do(func() { close(m.release) })
}

// Ran returns how many times an activity ran.
func (m *MovedActivities) Ran() int32 {
	return m.ran.Load()
}

// Client returns the client of the worker on daprd 0.
func (m *MovedActivities) Client() *client.TaskHubGrpcClient {
	return m.client
}

// IDs returns the instances StartMovedActivities started.
func (m *MovedActivities) IDs() []api.InstanceID {
	return m.ids
}

// WaitAllCompleted waits until every workflow completed with the activity's
// output.
func (m *MovedActivities) WaitAllCompleted(t *testing.T, ctx context.Context, within time.Duration) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range m.ids {
			meta, err := m.client.FetchWorkflowMetadata(ctx, id)
			if assert.NoError(c, err) {
				assert.Equal(c, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
				assert.Equal(c, `"`+m.output+`"`, meta.GetOutput().GetValue(), id)
			}
		}
	}, within, 200*time.Millisecond)
}

// minMovedKeys is the fewest running activities MoveKeys moves from. A
// joining daprd takes about half of the keys, and with two daprds never less
// than about 40% of them, but no one key is sure to move: with 24 keys the
// chance that none does is below one in a hundred thousand for any pair of
// addresses, and with 12 it was one in a few thousand, which a CI run of
// every mode reaches.
const minMovedKeys = 24

// MoveKeys connects a worker to daprd index, so that placement moves about
// half of the keys to it, and waits until daprd 0 has applied the move: it
// halted the activity actors, running there, of the keys that moved. The
// worker's Disconnect moves them back. At least minMovedKeys activities must
// run on daprd 0.
func (w *Workflow) MoveKeys(t *testing.T, ctx context.Context, index int) *ConnectedWorker {
	t.Helper()
	activityType := w.ActivityActorType(0)
	before, _ := w.DaprN(0).ActiveActorCount(t, ctx, activityType)
	require.GreaterOrEqual(t, before, minMovedKeys, "too few activities run on daprd 0 for a key to move for sure")
	worker := w.ConnectWorkerN(t, ctx, index, w.RegistryN(index))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, w.HostsActorType(c, ctx, index, w.ExecutorActorType(index)))
		n, _ := w.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, before, "no key has moved from daprd 0 yet")
	}, 20*time.Second, 50*time.Millisecond)
	return worker
}

// AssertReportRows asserts that daprd reporter wrote report rows and that
// daprd 0 took the results they hold, pushed on its nudge streams or read
// from the rows: the moved keys' path ran.
func (w *Workflow) AssertReportRows(t *testing.T, ctx context.Context, reporter int) {
	t.Helper()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, w.DaprN(reporter).Metrics(c, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:report_row", "task_type:activity"))
		m := w.DaprN(0).Metrics(c, ctx)
		assert.Positive(c, m.SumWithLabels("dapr_runtime_workflow_completion_route_count", "route:orphan_push", "task_type:activity")+
			m.SumWithLabels("dapr_runtime_workflow_completion_route_count", "route:orphan_report", "task_type:activity"))
	}, 10*time.Second, 100*time.Millisecond)
}

// AssertTokenlessPushed asserts that daprd reporter had results with no
// completion token and no waiter for them, which it pushed on the nudge
// streams attached and never wrote to a row, and that daprd 0 took results
// pushed on its nudge streams: the moved keys' path ran.
func (w *Workflow) AssertTokenlessPushed(t *testing.T, ctx context.Context, reporter int) {
	t.Helper()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, w.DaprN(reporter).Metrics(c, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:report_tokenless", "task_type:activity"))
		assert.Positive(c, w.DaprN(0).Metrics(c, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:orphan_push", "task_type:activity"))
	}, 10*time.Second, 100*time.Millisecond)
}

// RowReads returns how many results daprd 0 took from reads of report rows,
// and how many as they were pushed on its nudge streams.
func (w *Workflow) RowReads(t assert.TestingT, ctx context.Context) (read, pushed float64) {
	m := w.DaprN(0).Metrics(t, ctx)
	return m.SumWithLabels("dapr_runtime_workflow_completion_route_count", "route:orphan_report", "task_type:activity"),
		m.SumWithLabels("dapr_runtime_workflow_completion_route_count", "route:orphan_push", "task_type:activity")
}
