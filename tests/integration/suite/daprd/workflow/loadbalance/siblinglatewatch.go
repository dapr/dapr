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
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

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
	suite.Register(new(siblinglatewatch))
}

// siblinglatewatch stands in for a 1.18 waiter during a rolling upgrade. A
// 1.18 daprd waits for an activity's result on the task's key in its own
// format, "<instance>/<task>", with one watch stream that names no task type
// and acknowledges nothing, and it never opens another. Here the result
// reaches the task's key in this version's format first and parks there with
// no waiter and no watch stream, so its executor actor forwards a twin to the
// 1.18 key. The 1.18 watch reaches that key seconds later. It must still be
// served the result, and the result on this version's key must then go.
type siblinglatewatch struct {
	workflow *workflow.Workflow
}

func (s *siblinglatewatch) Setup(t *testing.T) []framework.Option {
	// The gate holds this version's own watch stream back, and stays
	// closed: the 1.18 watch stands in for it.
	s.workflow = workflow.New(t,
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(exec.WithEnvVars(t,
			"DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK", "1000000",
			"DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE", filepath.Join(t.TempDir(), "never"),
		))),
	)

	return []framework.Option{
		framework.WithProcesses(s.workflow),
	}
}

func (s *siblinglatewatch) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)

	reg := s.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("siblinglatewatch", func(ctx *task.WorkflowContext) (any, error) {
		var out string
		err := ctx.CallActivity("act").Await(&out)
		return out, err
	}))
	require.NoError(t, reg.AddActivityN("act", func(task.ActivityContext) (any, error) {
		return "result", nil
	}))
	cl := s.workflow.BackendClient(t, ctx)

	_, err := cl.ScheduleNewWorkflow(ctx, "siblinglatewatch", api.WithInstanceID("siblinglatewatch"))
	require.NoError(t, err)

	// The result parks on the task's key, and its twin on the 1.18 key.
	d := s.workflow.Dapr()
	executorType := s.workflow.ExecutorActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := d.ActiveActorCount(c, ctx, executorType)
		assert.Equal(c, 2, n)
	}, time.Second*10, time.Millisecond*10)

	time.Sleep(time.Second * 3)

	// The watch a 1.18 daprd opens, over the API daprds call actors with.
	internal := d.InternalGRPCClient(t, ctx, s.workflow.Sentry(), d.AppID(), d.Namespace())
	stream, err := internal.CallActorStream(ctx, internalsv1pb.
		NewInternalInvokeRequest(executor.MethodWatchComplete).
		WithActor(executorType, "siblinglatewatch/0").
		WithContentType(invokev1.ProtobufContentType))
	require.NoError(t, err)
	res, err := stream.Recv()
	require.NoError(t, err, "the 1.18 waiter's watch was served nothing")
	var resp protos.ActivityResponse
	require.NoError(t, proto.Unmarshal(res.GetMessage().GetData().GetValue(), &resp))
	assert.JSONEq(t, `"result"`, resp.GetResult().GetValue())

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := d.ActiveActorCount(c, ctx, executorType)
		assert.Zero(c, n, "the result on this version's key stayed after the 1.18 waiter took its twin")
	}, time.Second*5, time.Millisecond*10)
}
