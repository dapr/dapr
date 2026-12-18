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
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(reportunreachable))
}

// reportunreachable keeps the results of running activities on the executor
// actors of a joined daprd, which then loses its worker, so their keys move
// back to the daprd that waits for them, whose worker stays connected. For
// longer than 10s nothing can reach the keys' owner: neither the joined daprd
// nor daprd 1, which the worker reported the results to
// (DAPR_WORKFLOW_TEST_OWNER_UNREACHABLE_FILE on both). The waiting daprd does
// not watch the keys' owners (DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE) until
// the joined daprd has lost its executor actor type, so the joined daprd
// cannot hand a result to it, and only a result daprd 1 sends again settles
// its wait: nothing else does while its worker is connected. The hold ends
// well within the follow timeout, so no wait gives up. Every workflow must
// complete, with each activity run once.
type reportunreachable struct {
	workflow    *workflow.Workflow
	reporter    *logline.LogLine
	unreachable string
	gate        string
	appID       string
}

const (
	reportunreachableInstances = 24
	// reportunreachableFor is longer than the first, fast phase of a
	// retiring executor actor's handoff, after which it tries every 10s.
	reportunreachableFor = 11 * time.Second
)

func (r *reportunreachable) Setup(t *testing.T) []framework.Option {
	r.appID = uuid.NewString()
	r.unreachable = filepath.Join(t.TempDir(), "unreachable")
	r.gate = filepath.Join(t.TempDir(), "open")
	r.reporter = logline.New(t, logline.WithCaptureAll())
	r.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(r.appID),
			daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE", r.gate)),
		),
		workflow.WithDaprdOptions(1,
			daprd.WithAppID(r.appID),
			daprd.WithExecOptions(
				exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_OWNER_UNREACHABLE_FILE", r.unreachable),
				exec.WithStdout(r.reporter.Stdout()),
				exec.WithStderr(r.reporter.Stderr()),
			),
		),
	)

	return []framework.Option{
		framework.WithProcesses(r.reporter, r.workflow),
	}
}

func (r *reportunreachable) Run(t *testing.T, ctx context.Context) {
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
		require.NoError(t, reg.AddWorkflowN("reportunreachable", func(ctx *task.WorkflowContext) (any, error) {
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

	ids := make([]api.InstanceID, reportunreachableInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("reportunreachable-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "reportunreachable", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := r.workflow.ActivityActorType(0)
	executorType := "dapr.internal.default." + r.appID + ".executor"
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(reportunreachableInstances), ran.Load())
		n, _ := r.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, reportunreachableInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// A daprd with a worker of its own joins and takes about half of the
	// keys.
	joined := r.workflow.NewDaprd(t,
		daprd.WithAppID(r.appID),
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_OWNER_UNREACHABLE_FILE", r.unreachable)),
	)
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
		assert.Less(c, n, reportunreachableInstances, "no running activity's key moved off daprd 0")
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
		assert.GreaterOrEqual(c, taken+kept, reportunreachableInstances)
	}, time.Second*15, time.Millisecond*10)

	// Nothing can reach the keys' owners, and the joined daprd loses its
	// worker and its executor actor type, so the keys move back to daprd 0.
	require.NoError(t, os.WriteFile(r.unreachable, nil, 0o600))
	disconnect()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, hosted := joined.ActiveActorCount(c, ctx, executorType)
		assert.False(c, hosted)
	}, time.Second*15, time.Millisecond*10)
	require.NoError(t, os.WriteFile(r.gate, nil, 0o600))

	time.Sleep(reportunreachableFor)
	require.NoError(t, os.Remove(r.unreachable))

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
		assert.Empty(c, stalled, "workflows stalled after their result's owner was unreachable for longer than 10s")
	}, time.Second*10, time.Millisecond*100)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue(), id)
	}
	assert.Equal(t, int32(reportunreachableInstances), ran.Load(), "an activity ran again")
	assert.Positive(t, r.reporter.Count("TEST INJECTION: the owner of the executor key is unreachable"),
		"daprd 1 did not try to send a result while the owner was unreachable")
}
