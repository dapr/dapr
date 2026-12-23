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
	suite.Register(new(tokenlesscopy))
}

// tokenlesscopy runs workflows that continue as new once, under pull
// dispatch on two daprds of this version, daprds 1 and 2, each with a worker
// that sends no completion token and whose reports go to the other one. A
// first generation's result often reaches its waiter through the key's
// owner, which pushes it on the waiter's nudge stream. Then a release daprd,
// daprd 0, joins with a worker, and placement moves about a third of the keys
// to it. The release keeps a result handed off with a key, and gives it to
// the next dispatch of the key, as its own: so a daprd of this version keeps
// no copy with no token that no waiter of the release waited for as it came,
// and hands none off. Every workflow's second generation then completes with
// its own result.
type tokenlesscopy struct {
	workflow *workflow.Workflow
}

func (c *tokenlesscopy) Setup(t *testing.T) []framework.Option {
	// From 1.19.4 the release reads report rows.
	legacy := wfupgrade.LegacyDaprd(t, [3]int{1, 19, 0}, [3]int{1, 19, 4})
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
	c.workflow = workflow.New(t,
		workflow.WithDaprds(3),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID), daprd.WithExecPath(legacy)),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID), config),
		workflow.WithDaprdOptions(2, daprd.WithAppID(appID), config),
	)
	return []framework.Option{framework.WithProcesses(c.workflow)}
}

func (c *tokenlesscopy) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	for i := range 3 {
		reg := c.workflow.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("tokenlesscopy", func(ctx *task.WorkflowContext) (any, error) {
			var gen int
			if err := ctx.GetInput(&gen); err != nil {
				return nil, err
			}
			var out int
			if err := ctx.CallActivity("generation", task.WithActivityInput(gen)).Await(&out); err != nil {
				return nil, err
			}
			if gen == 0 {
				if err := ctx.WaitForSingleEvent("go", -1).Await(nil); err != nil {
					return nil, err
				}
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

	for i := 1; i <= 2; i++ {
		route := &workflow.RouteComplete{
			ClientConnInterface: c.workflow.DaprN(i).GRPCConn(t, ctx),
			Other:               c.workflow.DaprN(3-i).GRPCConn(t, ctx),
			DropToken:           true,
		}
		require.NoError(t, client.NewTaskHubGrpcClient(route, logger.New(t)).StartWorkItemListener(ctx, c.workflow.RegistryN(i)))
		c.workflow.WaitForExactlyConnectedWorkersN(t, ctx, i, 1)
	}

	const instances = 72
	cl := client.NewTaskHubGrpcClient(c.workflow.DaprN(1).GRPCConn(t, ctx), logger.New(t))
	ids := make([]api.InstanceID, 0, instances)
	for range instances {
		id, err := cl.ScheduleNewWorkflow(ctx, "tokenlesscopy", api.WithInput(0))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	// Every first generation took its result and waits for the event, its
	// workflow actor active on daprd 1 or 2.
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		for _, id := range ids {
			hist, err := cl.GetInstanceHistory(ctx, id)
			if assert.NoError(col, err) {
				var completed bool
				for _, e := range hist.GetEvents() {
					completed = completed || e.GetTaskCompleted() != nil
				}
				assert.True(col, completed, id)
			}
		}
	}, 20*time.Second, 100*time.Millisecond)
	assert.Positive(t, c.workflow.DaprN(1).Metrics(t, ctx).SumWithLabels(
		"dapr_runtime_workflow_completion_route_count", "route:report_tokenless", "task_type:activity")+
		c.workflow.DaprN(2).Metrics(t, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:report_tokenless", "task_type:activity"),
		"no first generation's result reached the owner of its key with no waiter there")

	// daprd 0 joins: once daprds 1 and 2 have halted the workflow actors of
	// the keys that moved, they have retired the executor actors of the keys
	// that moved too.
	workflowType := c.workflow.WorkflowActorType(1)
	active := func(col assert.TestingT) int {
		n1, _ := c.workflow.DaprN(1).ActiveActorCount(col, ctx, workflowType)
		n2, _ := c.workflow.DaprN(2).ActiveActorCount(col, ctx, workflowType)
		return n1 + n2
	}
	before := active(t)
	require.GreaterOrEqual(t, before, 24, "too few workflow actors are active for a key to move for sure")
	route := &workflow.RouteComplete{
		ClientConnInterface: c.workflow.DaprN(0).GRPCConn(t, ctx),
		Other:               c.workflow.DaprN(0).GRPCConn(t, ctx),
		DropToken:           true,
	}
	require.NoError(t, client.NewTaskHubGrpcClient(route, logger.New(t)).StartWorkItemListener(ctx, c.workflow.RegistryN(0)))
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		assert.Less(col, active(col), before, "no key has moved to daprd 0 yet")
	}, 20*time.Second, 50*time.Millisecond)

	for _, id := range ids {
		require.NoError(t, cl.RaiseEvent(ctx, id, "go"))
	}
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		for _, id := range ids {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if assert.NoError(col, err) {
				assert.Equal(col, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
			}
		}
	}, 20*time.Second, 200*time.Millisecond)
	var wrong []api.InstanceID
	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		if meta.GetOutput().GetValue() != "1" {
			wrong = append(wrong, id)
		}
	}
	assert.Empty(t, wrong, "these completed with the first generation's result")
}
