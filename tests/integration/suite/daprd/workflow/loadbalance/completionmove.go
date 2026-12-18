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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	suite.Register(new(completionmove))
}

// completionmove runs activities on daprd 0 and sends their completions to
// daprd 1. While the activities run, placement moves some of their keys to
// daprd 1. Every workflow must still complete.
type completionmove struct {
	workflow *workflow.Workflow
}

func (c *completionmove) Setup(t *testing.T) []framework.Option {
	appID := uuid.NewString()
	c.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID)),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID)),
	)
	return []framework.Option{framework.WithProcesses(c.workflow)}
}

func (c *completionmove) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	releaseCtx, release := context.WithCancel(ctx)
	t.Cleanup(release)
	var started atomic.Int32
	for i := range 2 {
		reg := c.workflow.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("wf", func(ctx *task.WorkflowContext) (any, error) {
			return nil, ctx.CallActivity("act").Await(nil)
		}))
		require.NoError(t, reg.AddActivityN("act", func(task.ActivityContext) (any, error) {
			started.Add(1)
			<-releaseCtx.Done()
			return nil, nil
		}))
	}

	// The only worker is on daprd 0, so daprd 0 runs every activity.
	cl := client.NewTaskHubGrpcClient(fgrpc.RouteMethod(
		c.workflow.DaprN(0).GRPCConn(t, ctx),
		protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName,
		c.workflow.DaprN(1).GRPCConn(t, ctx),
	), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, c.workflow.RegistryN(0)))
	c.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, 0, 24)
	for range 24 {
		id, err := cl.ScheduleNewWorkflow(ctx, "wf")
		require.NoError(t, err)
		ids = append(ids, id)
	}
	activityType := c.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		assert.Equal(col, len(ids), int(started.Load()))
		n, _ := c.workflow.DaprN(0).ActiveActorCount(col, ctx, activityType)
		assert.Equal(col, len(ids), n)
	}, time.Second*20, time.Millisecond*10)

	// A worker on daprd 1 moves some keys to daprd 1. Then the activities
	// finish, and their completions go to daprd 1.
	c.workflow.BackendClientN(t, ctx, 1)
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		n, _ := c.workflow.DaprN(0).ActiveActorCount(col, ctx, activityType)
		assert.Less(col, n, len(ids), "no running activity's key moved off daprd 0")
	}, time.Second*10, time.Millisecond*10)
	release()

	require.EventuallyWithT(t, func(col *assert.CollectT) {
		for _, id := range ids {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if assert.NoError(col, err) {
				assert.Equal(col, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
			}
		}
	}, time.Second*20, time.Millisecond*500)
}
