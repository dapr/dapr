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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(tokenlesscontinue))
}

// tokenlesscontinue runs workflows whose first generation starts a slow
// activity and continues as new before it returns. The second generation
// schedules an activity under the same task ID, so under the same key, and
// waits for it while the first one is still running. Each daprd has a worker
// that reports to the other daprd, with the completion token of each
// dispatch. The first generation's result comes while the second
// generation's dispatch waits, wherever it waits, and does not complete it:
// the engine checks the token. A worker that sends no token can still
// complete the second generation with the first one's result, as before:
// nothing in such a result tells which execution of the workflow it is for.
type tokenlesscontinue struct {
	workflow *workflow.Workflow
}

func (c *tokenlesscontinue) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.NewClustered(t, 2)
	return []framework.Option{framework.WithProcesses(c.workflow)}
}

func (c *tokenlesscontinue) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	for i := range 2 {
		reg := c.workflow.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("continue", func(ctx *task.WorkflowContext) (any, error) {
			var gen int
			if err := ctx.GetInput(&gen); err != nil {
				return nil, err
			}
			if gen == 0 {
				ctx.CallActivity("work", task.WithActivityInput(0))
				if err := ctx.CreateTimer(500 * time.Millisecond).Await(nil); err != nil {
					return nil, err
				}
				ctx.ContinueAsNew(1)
				return nil, nil
			}
			var out int
			err := ctx.CallActivity("work", task.WithActivityInput(1)).Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("work", func(actx task.ActivityContext) (any, error) {
			var gen int
			if err := actx.GetInput(&gen); err != nil {
				return nil, err
			}
			// The first generation's activity returns while the second's
			// still runs.
			select {
			case <-time.After(time.Duration(2+2*gen) * time.Second):
			case <-actx.Context().Done():
				return nil, actx.Context().Err()
			}
			return gen, nil
		}))
	}

	for i := range 2 {
		route := &workflow.RouteComplete{
			ClientConnInterface: c.workflow.DaprN(i).GRPCConn(t, ctx),
			Other:               c.workflow.DaprN(1-i).GRPCConn(t, ctx),
		}
		require.NoError(t, client.NewTaskHubGrpcClient(route, logger.New(t)).StartWorkItemListener(ctx, c.workflow.RegistryN(i)))
		c.workflow.WaitForExactlyConnectedWorkersN(t, ctx, i, 1)
	}

	cl := client.NewTaskHubGrpcClient(c.workflow.DaprN(0).GRPCConn(t, ctx), logger.New(t))
	const instances = 24
	outputs := make([]string, instances)
	wctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var eg errgroup.Group
	for i := range instances {
		eg.Go(func() error {
			id, err := cl.ScheduleNewWorkflow(wctx, "continue", api.WithInput(0))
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
}
