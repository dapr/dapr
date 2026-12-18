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

	"github.com/dapr/dapr/tests/integration/framework"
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
	suite.Register(new(executormovenofeature))
}

// executormovenofeature makes the same key moves as executormove without
// WorkflowsClusteredDeployment. An app's worker can then only complete its
// work items on its own daprd, so the worker calls daprd 0 for everything,
// and the moves must not hold up any workflow.
type executormovenofeature struct {
	workflow *workflow.Workflow
	appID    string
}

func (e *executormovenofeature) Setup(t *testing.T) []framework.Option {
	e.appID = uuid.NewString()
	e.workflow = workflow.New(t,
		workflow.WithDaprds(1),
		workflow.WithClusteredDeployment(false),
		workflow.WithDaprdOptions(0, daprd.WithAppID(e.appID)),
	)

	return []framework.Option{
		framework.WithProcesses(e.workflow),
	}
}

func (e *executormovenofeature) Run(t *testing.T, ctx context.Context) {
	e.workflow.WaitUntilRunning(t, ctx)

	const instances = 24

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var started atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("executormovenofeature", func(ctx *task.WorkflowContext) (any, error) {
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
	cl := client.NewTaskHubGrpcClient(e.workflow.DaprN(0).GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, e.workflow.RegistryN(0)))
	e.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, instances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("executormovenofeature-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "executormovenofeature", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := e.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(instances), started.Load())
		n, _ := e.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, instances, n)
	}, time.Second*15, time.Millisecond*10)

	// A new daprd of the app joins with a worker. Placement adds it to the
	// ring of every workflow actor type and moves about half of the keys
	// to it, and daprd 0 drops the activity actors of the keys that moved.
	joined := task.NewTaskRegistry()
	register(joined)
	e.workflow.Join(t, ctx, e.workflow.NewDaprd(t, daprd.WithAppID(e.appID)), joined)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := e.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, instances, "no running activity's key moved off daprd 0")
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
