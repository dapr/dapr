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
	"strconv"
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
	suite.Register(new(remotekey))
}

// remotekey covers activity waits that find their executor key on another
// daprd when they register, as when the registration's placement lookup is
// answered from a table that moved the key after the dispatch. A test-only
// injection on daprd 0, the waiting daprd, makes every activity wait see
// that. Two new daprds then join, one after the other, and move keys again,
// and the waiting daprd's watch streams drop the first results they receive,
// as a placement round cuts a stream after the send. Each wait must keep
// going until its result arrives: every activity runs once and every
// workflow completes.
type remotekey struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
	appID    string
}

const remotekeyInstances = 24

func (r *remotekey) Setup(t *testing.T) []framework.Option {
	r.appID = uuid.NewString()
	r.logline = logline.New(t, logline.WithCaptureAll())
	r.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(r.appID),
			daprd.WithExecOptions(
				exec.WithEnvVars(t,
					"DAPR_WORKFLOW_TEST_REMOTE_AT_DISPATCH", strconv.Itoa(remotekeyInstances),
					"DAPR_WORKFLOW_TEST_CUT_WATCH_RESULTS", strconv.Itoa(remotekeyInstances),
				),
				exec.WithStdout(r.logline.Stdout()),
				exec.WithStderr(r.logline.Stderr()),
			),
		),
		workflow.WithDaprdOptions(1, daprd.WithAppID(r.appID)),
	)

	return []framework.Option{
		framework.WithProcesses(r.logline, r.workflow),
	}
}

func (r *remotekey) Run(t *testing.T, ctx context.Context) {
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
		require.NoError(t, reg.AddWorkflowN("remotekey", func(ctx *task.WorkflowContext) (any, error) {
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
	// worker's CompleteActivityTask calls go to daprd 1, which forwards each
	// result to the executor actor at its key's owner.
	cl := client.NewTaskHubGrpcClient(fgrpc.RouteMethod(
		r.workflow.DaprN(0).GRPCConn(t, ctx),
		protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName,
		r.workflow.DaprN(1).GRPCConn(t, ctx),
	), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, r.workflow.RegistryN(0)))
	r.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, remotekeyInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("remotekey-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "remotekey", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := r.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(remotekeyInstances), ran.Load())
		assert.Equal(c, remotekeyInstances, r.logline.Count("TEST INJECTION: treating the executor key of activity task"))
		n, _ := r.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, remotekeyInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// Two daprds join. Whether a given join takes any of daprd 0's keys
	// depends on the hash ring, so only the keys moved by both together are
	// checked.
	for range 2 {
		joined := task.NewTaskRegistry()
		register(joined)
		r.workflow.Join(t, ctx, r.workflow.NewDaprd(t, daprd.WithAppID(r.appID)), joined)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := r.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, remotekeyInstances, "no running activity's key moved off daprd 0")
	}, time.Second*10, time.Millisecond*10)

	released.Store(true)
	close(release)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, r.logline.Count("TEST INJECTION: cutting the watch stream"))
	}, time.Second*10, time.Millisecond*10, "no watch stream received a result to cut")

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
		assert.Empty(c, stalled, "workflows stalled after their activity's key was on another daprd at dispatch")
	}, time.Second*30, time.Millisecond*250)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue(), id)
	}
	assert.Equal(t, int32(remotekeyInstances), ran.Load(),
		"an activity ran again: its wait failed on a broken watch stream")
}
