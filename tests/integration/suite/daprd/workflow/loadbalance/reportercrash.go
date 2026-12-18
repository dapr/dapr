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
	"os"
	"path/filepath"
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
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(reportercrash))
}

// reportercrash keeps the results of running activities on the executor
// actors of a joined daprd while the daprd that waits for them does not watch
// the keys' owners yet (DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE). daprd 1, which
// the worker reported the results to, is then killed, so the worker's reports
// fail, and this worker does not report them again. The joined daprd must
// keep the results for their waiter, which then watches the keys' owners and
// takes them. Every workflow must complete, with each activity run once.
type reportercrash struct {
	workflow *workflow.Workflow
	gate     string
	appID    string
}

const reportercrashInstances = 24

func (r *reportercrash) Setup(t *testing.T) []framework.Option {
	r.appID = uuid.NewString()
	r.gate = filepath.Join(t.TempDir(), "open")
	r.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(r.appID),
			daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE", r.gate)),
		),
		workflow.WithDaprdOptions(1, daprd.WithAppID(r.appID)),
	)

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *reportercrash) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var ran atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("reportercrash", func(ctx *task.WorkflowContext) (any, error) {
			var out string
			err := ctx.CallActivity("hold").Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("hold", func(task.ActivityContext) (any, error) {
			ran.Add(1)
			<-release
			return workflow.DoneOutput, nil
		}))
	}
	register(r.workflow.RegistryN(0))

	// Only daprd 0 has a worker, so it dispatches every activity. The
	// worker's CompleteActivityTask calls go to daprd 1, which sends each
	// result to the executor actor at its key's owner.
	cl := client.NewTaskHubGrpcClient(fgrpc.RouteMethod(
		r.workflow.DaprN(0).GRPCConn(t, ctx),
		protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName,
		r.workflow.DaprN(1).GRPCConn(t, ctx),
	), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, r.workflow.RegistryN(0)))
	r.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, reportercrashInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("reportercrash-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "reportercrash", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := r.workflow.ActivityActorType(0)
	executorType := "dapr.internal.default." + r.appID + ".executor"
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(reportercrashInstances), ran.Load())
		n, _ := r.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, reportercrashInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// A daprd with a worker of its own joins and takes about half of the
	// keys.
	joined := r.workflow.NewDaprd(t, daprd.WithAppID(r.appID))
	joinedReg := task.NewTaskRegistry()
	register(joinedReg)
	joined.Run(t, ctx)
	t.Cleanup(func() { joined.Cleanup(t) })
	joined.WaitUntilRunning(t, ctx)
	workerCtx, disconnect := context.WithCancel(ctx)
	t.Cleanup(disconnect)
	joinedCl := client.NewTaskHubGrpcClient(joined.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, joinedCl.StartWorkItemListener(workerCtx, joinedReg))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := r.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, reportercrashInstances, "no running activity's key moved off daprd 0")
	}, time.Second*15, time.Millisecond*10)

	// The activities finish, and daprd 1 sends every result to the executor
	// actor at its key's owner: the waiting daprd takes those of the keys it
	// owns, and the joined daprd keeps the others.
	released.Store(true)
	close(release)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		taken := int(r.workflow.DaprN(1).Metrics(c, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:complete_actor", "task_type:activity"))
		kept, _ := joined.ActiveActorCount(c, ctx, executorType)
		assert.Positive(c, kept)
		assert.GreaterOrEqual(c, taken+kept, reportercrashInstances)
	}, time.Second*15, time.Millisecond*10)

	// daprd 1 dies while the joined daprd keeps the results it sent there,
	// and the waiting daprd then watches the keys' owners.
	r.workflow.DaprN(1).Kill(t)
	require.NoError(t, os.WriteFile(r.gate, nil, 0o600))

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
		assert.Empty(c, stalled, "workflows stalled after the daprd their activity reported to was killed")
	}, time.Second*10, time.Millisecond*100)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue(), id)
	}
	assert.Equal(t, int32(reportercrashInstances), ran.Load(), "an activity ran again")
}
