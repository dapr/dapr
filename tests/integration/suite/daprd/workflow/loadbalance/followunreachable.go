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
	suite.Register(new(followunreachable))
}

// followunreachable moves the executor keys of running activities to a new
// daprd, as executormove does, while the daprd that waits for their results
// cannot reach that daprd: every activity watch stream it opens fails
// (DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_UNREACHABLE_FILE). Once no attempt
// to watch a key's owner has reached it for the follow timeout
// (DAPR_WORKFLOW_TEST_FOLLOW_TIMEOUT), the wait must end, which frees the
// activity's execution claim, so the workflow's janitor runs the activity
// again where it can report, and every workflow completes. While the wait
// lasts, the claim keeps the janitor from running it again.
type followunreachable struct {
	workflow *workflow.Workflow
	waiter   *logline.LogLine
	appID    string
}

const (
	followunreachableInstances = 12
	followunreachableTimeout   = 3 * time.Second
	followunreachableJanitor   = 2 * time.Second
	followunreachableGaveUp    = "running the activity again"
)

func (f *followunreachable) Setup(t *testing.T) []framework.Option {
	f.appID = uuid.NewString()
	unreachable := filepath.Join(t.TempDir(), "unreachable")
	require.NoError(t, os.WriteFile(unreachable, nil, 0o600))
	f.waiter = logline.New(t, logline.WithCaptureAll())
	f.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(f.appID),
			daprd.WithExecOptions(
				exec.WithEnvVars(t,
					"DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_UNREACHABLE_FILE", unreachable,
					"DAPR_WORKFLOW_TEST_FOLLOW_TIMEOUT", followunreachableTimeout.String(),
				),
				exec.WithStdout(f.waiter.Stdout()),
				exec.WithStderr(f.waiter.Stderr()),
			),
			daprd.WithWorkflowJanitorPeriod(t, followunreachableJanitor),
		),
		workflow.WithDaprdOptions(1,
			daprd.WithAppID(f.appID),
			daprd.WithWorkflowJanitorPeriod(t, followunreachableJanitor),
		),
	)

	return []framework.Option{
		framework.WithProcesses(f.waiter, f.workflow),
	}
}

func (f *followunreachable) Run(t *testing.T, ctx context.Context) {
	f.workflow.WaitUntilRunning(t, ctx)

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var ran atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("followunreachable", func(ctx *task.WorkflowContext) (any, error) {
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
	register(f.workflow.RegistryN(0))

	// Only daprd 0 has a worker, so it dispatches every activity. The
	// worker's CompleteActivityTask calls go to daprd 1, which sends each
	// result to the executor actor at its key's owner.
	cl := client.NewTaskHubGrpcClient(fgrpc.RouteMethod(
		f.workflow.DaprN(0).GRPCConn(t, ctx),
		protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName,
		f.workflow.DaprN(1).GRPCConn(t, ctx),
	), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, f.workflow.RegistryN(0)))
	f.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, followunreachableInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("followunreachable-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "followunreachable", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := f.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(followunreachableInstances), ran.Load())
		n, _ := f.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, followunreachableInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// A new daprd of the app joins with a worker and takes about half of
	// the keys. daprd 0 follows each key that moved, and cannot reach it.
	joined := task.NewTaskRegistry()
	register(joined)
	f.workflow.Join(t, ctx, f.workflow.NewDaprd(t,
		daprd.WithAppID(f.appID),
		daprd.WithWorkflowJanitorPeriod(t, followunreachableJanitor),
	), joined)
	var moved int
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := f.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		moved = followunreachableInstances - n
		assert.Positive(c, moved, "no running activity's key moved off daprd 0")
	}, time.Second*10, time.Millisecond*10)

	// The activities finish. daprd 1 sends the results of the keys that
	// moved to the new daprd, which keeps them for daprd 0's waits, which
	// cannot watch for them there.
	released.Store(true)
	close(release)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, f.waiter.Count(followunreachableGaveUp), "no wait gave up")
	}, followunreachableTimeout*4, time.Millisecond*50)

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
		assert.Empty(c, stalled, "workflows stalled while the daprd that waits for their result could not reach its key's owner")
	}, time.Second*15, time.Millisecond*100)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue(), id)
	}
	assert.Greater(t, ran.Load(), int32(followunreachableInstances), "no activity ran again")
}
