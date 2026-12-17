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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(siblinglateresult))
}

// siblinglateresult stands in for a 1.18 daprd that reports an activity's
// result during a rolling upgrade. A 1.18 daprd sends it to the task's key in
// its own format, "<instance>/<task>", where nothing waits, so the executor
// actor there forwards a twin to the task's key in this version's format.
// This version's waiter reaches that key seconds later. It must still be
// served the result, and the result on the 1.18 key must then go.
type siblinglateresult struct {
	workflow *workflow.Workflow
	gate     string
}

func (s *siblinglateresult) Setup(t *testing.T) []framework.Option {
	s.gate = filepath.Join(t.TempDir(), "open")
	s.workflow = workflow.New(t,
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(exec.WithEnvVars(t,
			"DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK", "1000000",
			"DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE", s.gate,
		))),
	)

	return []framework.Option{
		framework.WithProcesses(s.workflow),
	}
}

func (s *siblinglateresult) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)

	// The activity itself never reports a result: the 1.18 daprd does.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	reg := s.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("siblinglateresult", func(ctx *task.WorkflowContext) (any, error) {
		var out string
		err := ctx.CallActivity("act").Await(&out)
		return out, err
	}))
	require.NoError(t, reg.AddActivityN("act", func(task.ActivityContext) (any, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return "this version", nil
	}))
	cl := s.workflow.BackendClient(t, ctx)

	id, err := cl.ScheduleNewWorkflow(ctx, "siblinglateresult", api.WithInstanceID("siblinglateresult"))
	require.NoError(t, err)
	select {
	case <-started:
	case <-time.After(time.Second * 10):
		require.Fail(t, "the activity did not start")
	}

	// The call a 1.18 daprd makes, over the API daprds call actors with.
	data, err := proto.Marshal(&protos.ActivityResponse{
		InstanceId: string(id),
		TaskId:     0,
		Result:     wrapperspb.String(`"1.18"`),
	})
	require.NoError(t, err)
	d := s.workflow.Dapr()
	internal := d.InternalGRPCClient(t, ctx, s.workflow.Sentry(), d.AppID(), d.Namespace())
	_, err = internal.CallActor(ctx, internalsv1pb.
		NewInternalInvokeRequest(executor.MethodComplete).
		WithActor(s.workflow.ExecutorActorType(0), "siblinglateresult/0").
		WithData(data).
		WithContentType(invokev1.ProtobufContentType))
	require.NoError(t, err)

	// The result parks on the 1.18 key, and its twin on the task's key.
	executorType := s.workflow.ExecutorActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := d.ActiveActorCount(c, ctx, executorType)
		assert.Equal(c, 2, n)
	}, time.Second*10, time.Millisecond*10)

	time.Sleep(time.Second * 3)
	require.NoError(t, os.WriteFile(s.gate, nil, 0o600))

	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err, "the waiter that reached its key late was served nothing")
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	assert.JSONEq(t, `"1.18"`, meta.GetOutput().GetValue())

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := d.ActiveActorCount(c, ctx, executorType)
		assert.Zero(c, n, "the result on the 1.18 key stayed after the waiter took its twin")
	}, time.Second*5, time.Millisecond*10)
}
