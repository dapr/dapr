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
	suite.Register(new(twodispatches))
}

// firstInput and secondInput are the activity inputs of the two generations.
const (
	firstInput  = "first"
	secondInput = "second"
)

// twodispatches has two live dispatches of one activity key on two daprds.
// The first generation of each workflow starts an activity on daprd 0 that
// keeps running, and continues as new once the keys moved; the second
// generation schedules the same task again, which runs on daprd 1 where its
// key moved. Its worker reports to daprd 0, where the first dispatch's waiter
// discards the result by its completion token. That must not be answered as
// delivered: daprd 0 forwards it to the key's owner, and every second
// generation completes with its own result.
type twodispatches struct {
	workflow *workflow.Workflow
}

func (d *twodispatches) Setup(t *testing.T) []framework.Option {
	d.workflow = workflow.NewClustered(t, 2)
	return []framework.Option{framework.WithProcesses(d.workflow)}
}

func (d *twodispatches) Run(t *testing.T, ctx context.Context) {
	d.workflow.WaitUntilRunning(t, ctx)

	// As MoveKeys' minMovedKeys: enough keys that one moves for sure.
	const instances = 32
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var first, second atomic.Int32
	for i := range 2 {
		reg := d.workflow.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("twodispatches", func(ctx *task.WorkflowContext) (any, error) {
			var gen int
			if err := ctx.GetInput(&gen); err != nil {
				return nil, err
			}
			if gen == 0 {
				ctx.CallActivity("act", task.WithActivityInput(firstInput))
				if err := ctx.WaitForSingleEvent("go", -1).Await(nil); err != nil {
					return nil, err
				}
				ctx.ContinueAsNew(1)
				return nil, nil
			}
			var out string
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
				<-release
				return firstInput, nil
			}
			second.Add(1)
			return secondInput, nil
		}))
	}

	cl := d.workflow.BackendClientN(t, ctx, 0)
	ids := make([]api.InstanceID, 0, instances)
	for range instances {
		id, err := cl.ScheduleNewWorkflow(ctx, "twodispatches", api.WithInput(0))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.GreaterOrEqual(c, first.Load(), int32(instances))
	}, 20*time.Second, 10*time.Millisecond)

	// A worker on daprd 1 that reports to daprd 0 moves about half of the
	// keys to daprd 1. Daprd 0 halts the activities of the keys that moved.
	activityType := d.workflow.ActivityActorType(0)
	before, _ := d.workflow.DaprN(0).ActiveActorCount(t, ctx, activityType)
	route := &workflow.RouteComplete{
		ClientConnInterface: d.workflow.DaprN(1).GRPCConn(t, ctx),
		Other:               d.workflow.DaprN(0).GRPCConn(t, ctx),
	}
	require.NoError(t, client.NewTaskHubGrpcClient(route, logger.New(t)).StartWorkItemListener(ctx, d.workflow.RegistryN(1)))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, d.workflow.HostsActorType(c, ctx, 1, d.workflow.ExecutorActorType(1)))
		n, _ := d.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, before, "no key has moved from daprd 0 yet")
	}, 20*time.Second, 50*time.Millisecond)

	for _, id := range ids {
		require.NoError(t, cl.RaiseEvent(ctx, id, "go"))
	}

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range ids {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if assert.NoError(c, err) {
				assert.Equal(c, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
				assert.Equal(c, `"second"`, meta.GetOutput().GetValue(), id)
			}
		}
	}, 15*time.Second, 200*time.Millisecond)
	assert.Positive(t, route.Answered.Load(), "the second dispatches' results went to daprd 0")
}
