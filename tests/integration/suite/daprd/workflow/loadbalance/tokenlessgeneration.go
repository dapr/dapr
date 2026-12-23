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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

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
	suite.Register(new(tokenlessgeneration))
}

// tokenlessgeneration runs workflows that continue as new once, under pull
// dispatch on two daprds, each with a worker that sends no completion token
// and whose reports go to the other daprd. The second generation schedules
// the same activity, under the same key, a moment after the first one's
// result came. The key's owner writes no result with no token to a row: it
// pushes it on the nudge streams attached as it comes, which a dispatch whose
// key's owner is another daprd opens before its work item goes out. So the
// second generation's dispatch never takes the first one's result, which
// would complete its workflow with it. No key moves.
type tokenlessgeneration struct {
	workflow *workflow.Workflow
}

func (g *tokenlessgeneration) Setup(t *testing.T) []framework.Option {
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
	g.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithFastPath(false),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID), config),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID), config),
	)
	return []framework.Option{framework.WithProcesses(g.workflow)}
}

func (g *tokenlessgeneration) Run(t *testing.T, ctx context.Context) {
	g.workflow.WaitUntilRunning(t, ctx)

	for i := range 2 {
		reg := g.workflow.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("generations", func(ctx *task.WorkflowContext) (any, error) {
			var gen int
			if err := ctx.GetInput(&gen); err != nil {
				return nil, err
			}
			var out int
			if err := ctx.CallActivity("generation", task.WithActivityInput(gen)).Await(&out); err != nil {
				return nil, err
			}
			if gen == 0 {
				ctx.ContinueAsNew(1)
				return nil, nil
			}
			return out, nil
		}))
		require.NoError(t, reg.AddActivityN("generation", func(actx task.ActivityContext) (any, error) {
			var gen int
			if err := actx.GetInput(&gen); err != nil {
				return nil, err
			}
			return gen, nil
		}))
	}

	routes := make([]*workflow.RouteComplete, 2)
	for i := range 2 {
		routes[i] = &workflow.RouteComplete{
			ClientConnInterface: g.workflow.DaprN(i).GRPCConn(t, ctx),
			Other:               g.workflow.DaprN(1-i).GRPCConn(t, ctx),
			DropToken:           true,
		}
		require.NoError(t, client.NewTaskHubGrpcClient(routes[i], logger.New(t)).StartWorkItemListener(ctx, g.workflow.RegistryN(i)))
		g.workflow.WaitForExactlyConnectedWorkersN(t, ctx, i, 1)
	}

	cl := client.NewTaskHubGrpcClient(g.workflow.DaprN(0).GRPCConn(t, ctx), logger.New(t))
	const instances = 72
	outputs := make([]string, instances)
	wctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var eg errgroup.Group
	for i := range instances {
		eg.Go(func() error {
			id, err := cl.ScheduleNewWorkflow(wctx, "generations", api.WithInput(0))
			if err != nil {
				return err
			}
			meta, err := cl.WaitForWorkflowCompletion(wctx, id)
			if err != nil {
				return err
			}
			if meta.GetRuntimeStatus() != api.RUNTIME_STATUS_COMPLETED {
				outputs[i] = meta.GetRuntimeStatus().String()
				return nil
			}
			outputs[i] = meta.GetOutput().GetValue()
			return nil
		})
	}
	require.NoError(t, eg.Wait())

	var wrong int
	for _, out := range outputs {
		if out != "1" {
			wrong++
		}
	}
	assert.Zero(t, wrong, "workflows that did not complete with the second generation's result: %v", outputs)
	assert.Positive(t, routes[0].Reports.Load()+routes[1].Reports.Load())
}
