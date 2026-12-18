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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(pulllatency))
}

// pulllatency runs short activities under pull dispatch on two daprds, each
// with a worker whose reports go to the other daprd, as through a load
// balancer. The daprd that dispatched an activity is often not the owner of
// its key, so the result reaches the waiter through the owner. Each workflow
// must complete within a moment of its activity returning, as before report
// rows: not after the waiter's first read of its report row, a second later.
type pulllatency struct {
	workflow *workflow.Workflow
}

const pullLatencyMax = 700 * time.Millisecond

func (p *pulllatency) Setup(t *testing.T) []framework.Option {
	appID := uuid.NewString()
	config := daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pulldispatch
spec:
  workflow:
    maxConcurrentActivityInvocations: 8
    activityDispatchMode: pull
`)
	p.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithFastPath(false),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID), config),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID), config),
	)
	return []framework.Option{framework.WithProcesses(p.workflow)}
}

func (p *pulllatency) Run(t *testing.T, ctx context.Context) {
	p.workflow.WaitUntilRunning(t, ctx)

	var lock sync.Mutex
	returned := make(map[string]time.Time)
	for i := range 2 {
		reg := p.workflow.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("quick", func(ctx *task.WorkflowContext) (any, error) {
			return nil, ctx.CallActivity("ping", task.WithActivityInput(string(ctx.ID))).Await(nil)
		}))
		require.NoError(t, reg.AddActivityN("ping", func(actx task.ActivityContext) (any, error) {
			var id string
			if err := actx.GetInput(&id); err != nil {
				return nil, err
			}
			lock.Lock()
			returned[id] = time.Now()
			lock.Unlock()
			return nil, nil
		}))
	}

	routes := make([]*workflow.RouteComplete, 2)
	for i := range 2 {
		routes[i] = &workflow.RouteComplete{
			ClientConnInterface: p.workflow.DaprN(i).GRPCConn(t, ctx),
			Other:               p.workflow.DaprN(1-i).GRPCConn(t, ctx),
		}
		require.NoError(t, client.NewTaskHubGrpcClient(routes[i], logger.New(t)).StartWorkItemListener(ctx, p.workflow.RegistryN(i)))
		p.workflow.WaitForExactlyConnectedWorkersN(t, ctx, i, 1)
	}

	cl := client.NewTaskHubGrpcClient(p.workflow.DaprN(0).GRPCConn(t, ctx), logger.New(t))
	const instances = 20
	for range instances {
		id, err := cl.ScheduleNewWorkflow(ctx, "quick")
		require.NoError(t, err)
		meta, err := cl.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		require.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus())

		lock.Lock()
		ret, ok := returned[string(id)]
		lock.Unlock()
		require.True(t, ok, id)
		latency := meta.GetLastUpdatedAt().AsTime().Sub(ret)
		assert.Less(t, latency, pullLatencyMax, "workflow %s completed %s after its activity returned", id, latency)
	}
	assert.Equal(t, int32(instances), routes[0].Reports.Load()+routes[1].Reports.Load(), "every report went to the other daprd")
}
