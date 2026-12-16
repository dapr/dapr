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
	suite.Register(new(ackcut))
}

// ackcut moves the executor keys of running activities to a new daprd, as
// executormove does, and then cuts the watch stream of the waiting daprd
// right after the executor actor at the key's new owner sent it the result,
// before the waiter read it. A placement round on the executor actor type or
// a network failure cuts a stream the same way. The executor actor must keep
// the result until the waiter acknowledges it and send it again, so every
// workflow completes.
//
// The cut is a test-only injection on daprd 0, the waiting daprd: the first
// ackcutInstances activity results that its watch streams receive are dropped
// and the stream ends with an error.
type ackcut struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
	appID    string
}

const ackcutInstances = 24

func (a *ackcut) Setup(t *testing.T) []framework.Option {
	a.appID = uuid.NewString()
	a.logline = logline.New(t, logline.WithCaptureAll())
	a.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(a.appID),
			daprd.WithExecOptions(
				exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_CUT_WATCH_RESULTS", strconv.Itoa(ackcutInstances)),
				exec.WithStdout(a.logline.Stdout()),
				exec.WithStderr(a.logline.Stderr()),
			),
		),
		workflow.WithDaprdOptions(1, daprd.WithAppID(a.appID)),
	)

	return []framework.Option{
		framework.WithProcesses(a.logline, a.workflow),
	}
}

func (a *ackcut) Run(t *testing.T, ctx context.Context) {
	a.workflow.WaitUntilRunning(t, ctx)

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var started atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("ackcut", func(ctx *task.WorkflowContext) (any, error) {
			var out string
			err := ctx.CallActivity("hold").Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("hold", func(task.ActivityContext) (any, error) {
			started.Add(1)
			<-release
			return workflow.DoneOutput, nil
		}))
	}
	register(a.workflow.RegistryN(0))

	// Only daprd 0 has a worker, so it hosts every workflow, activity and
	// executor actor, and dispatches every activity. The worker's
	// CompleteActivityTask calls go to daprd 1, which forwards each result
	// to the executor actor at its key's owner.
	cl := client.NewTaskHubGrpcClient(fgrpc.RouteMethod(
		a.workflow.DaprN(0).GRPCConn(t, ctx),
		protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName,
		a.workflow.DaprN(1).GRPCConn(t, ctx),
	), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, a.workflow.RegistryN(0)))
	a.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, ackcutInstances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("ackcut-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "ackcut", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := a.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(ackcutInstances), started.Load())
		n, _ := a.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, ackcutInstances, n)
	}, time.Second*15, time.Millisecond*10)

	// A new daprd of the app joins and takes about half of the keys. Their
	// results park on its executor actors, and daprd 0 watches them there.
	joined := task.NewTaskRegistry()
	register(joined)
	a.workflow.Join(t, ctx, a.workflow.NewDaprd(t, daprd.WithAppID(a.appID)), joined)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := a.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, ackcutInstances, "no running activity's key moved off daprd 0")
	}, time.Second*10, time.Millisecond*10)

	released.Store(true)
	close(release)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, a.logline.Count("TEST INJECTION: cutting the watch stream"))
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
		assert.Empty(c, stalled, "workflows stalled after the watch stream carrying their result was cut")
	}, time.Second*30, time.Millisecond*250)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"`+workflow.DoneOutput+`"`, meta.GetOutput().GetValue(), id)
	}
}
