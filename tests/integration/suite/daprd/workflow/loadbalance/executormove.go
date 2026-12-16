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
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/dapr/dapr/tests/integration/framework"
	fgrpc "github.com/dapr/dapr/tests/integration/framework/grpc"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(executormove))
	suite.Register(new(executormovenofeature))
}

// executormoveInstances is how many activities are in flight when the keys
// move. Which keys move depends on the daprds' addresses; with 24, the chance
// that none of them moves is about 1 in 16 million.
const executormoveInstances = 24

// executormove runs activities on daprd 0, then a new daprd of the same app
// joins and placement moves about half of the activities' keys to it while
// they run. Every workflow must then complete.
//
// With WorkflowsClusteredDeployment (executormove), the worker's
// CompleteActivityTask calls go to daprd 1, which runs no worker and so hosts
// no workflow actor: every result reaches a daprd that is neither the one
// that dispatched the activity nor the key's new owner, as behind a load
// balancer. daprd 1 forwards it to the executor actor at the key's new owner,
// where nothing waits for it unless the waiter on daprd 0 follows the key.
// The routing follows the reproduction in dapr/dapr#11332.
//
// Without the feature (executormovenofeature), an app's worker can only
// complete its work items on its own daprd, so the worker calls daprd 0 for
// everything, and the same moves must not hold up any workflow.
type executormove struct{ keymove }

type executormovenofeature struct{ keymove }

func (e *executormove) Setup(t *testing.T) []framework.Option {
	return e.setup(t, true)
}

func (e *executormovenofeature) Setup(t *testing.T) []framework.Option {
	return e.setup(t, false)
}

type keymove struct {
	clustered bool
	workflow  *workflow.Workflow
	appID     string
}

func (e *keymove) setup(t *testing.T, clustered bool) []framework.Option {
	e.clustered = clustered
	e.appID = uuid.NewString()

	daprds := 1
	if e.clustered {
		daprds = 2
	}
	opts := make([]workflow.Option, 0, 2+daprds)
	opts = append(opts,
		workflow.WithDaprds(daprds),
		workflow.WithClusteredDeployment(e.clustered),
	)
	for i := range daprds {
		opts = append(opts, workflow.WithDaprdOptions(i, daprd.WithAppID(e.appID)))
	}
	e.workflow = workflow.New(t, opts...)

	return []framework.Option{
		framework.WithProcesses(e.workflow),
	}
}

func (e *keymove) Run(t *testing.T, ctx context.Context) {
	e.workflow.WaitUntilRunning(t, ctx)

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var started atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("executormove", func(ctx *task.WorkflowContext) (any, error) {
			var out string
			err := ctx.CallActivity("hold").Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("hold", func(task.ActivityContext) (any, error) {
			started.Add(1)
			<-release
			return "done", nil
		}))
	}
	register(e.workflow.RegistryN(0))

	// Only daprd 0 has a worker, so it hosts every workflow, activity and
	// executor actor, and dispatches every activity.
	var conn grpc.ClientConnInterface = e.workflow.DaprN(0).GRPCConn(t, ctx)
	if e.clustered {
		conn = fgrpc.RouteMethod(conn,
			protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName,
			e.workflow.DaprN(1).GRPCConn(t, ctx))
	}
	cl := client.NewTaskHubGrpcClient(conn, logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, e.workflow.RegistryN(0)))
	e.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, executormoveInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("executormove-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "executormove", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := e.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(executormoveInstances), started.Load())
		n, _ := e.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, executormoveInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// A new daprd of the app joins with a worker. Placement adds it to the
	// ring of every workflow actor type and moves about half of the keys
	// to it, and daprd 0 drops the activity actors of the keys that moved.
	joined := task.NewTaskRegistry()
	register(joined)
	e.workflow.Join(t, ctx, e.workflow.NewDaprd(t, daprd.WithAppID(e.appID)), joined)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := e.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, executormoveInstances, "no running activity's key moved off daprd 0")
	}, time.Second*10, time.Millisecond*10)

	released.Store(true)
	close(release)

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
		assert.Empty(c, stalled, "workflows stalled after their running activity's executor key moved to another daprd")
	}, time.Second*20, time.Millisecond*250)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"done"`, meta.GetOutput().GetValue(), id)
	}
}
