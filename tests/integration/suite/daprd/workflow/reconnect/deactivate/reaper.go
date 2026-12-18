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

package deactivate

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(reaper))
}

// reaper verifies that when the workflow idle reaper deactivates an
// orchestrator actor while a WaitForInstanceCompletion stream is open, the
// stream closes with codes.Unavailable rather than codes.Unknown once the
// router's built-in retries exhaust.
type reaper struct {
	workflow *workflow.Workflow
}

func (r *reaper) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t,
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(exec.WithEnvVars(t,
			"DAPR_WORKFLOW_REAPER_SCAN_INTERVAL", "100ms",
			"DAPR_WORKFLOW_REAPER_IDLE_TTL", "1s",
		))),
	)

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *reaper) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	require.NoError(t, r.workflow.Registry().AddWorkflowN("reaped", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.WaitForSingleEvent("go", time.Hour).Await(nil)
	}))

	conn := r.workflow.Dapr().GRPCConn(t, ctx)
	c := client.NewTaskHubGrpcClient(conn, logger.New(t))
	require.NoError(t, c.StartWorkItemListener(ctx, r.workflow.Registry()))

	id, err := c.ScheduleNewWorkflow(ctx, "reaped")
	require.NoError(t, err)
	_, err = c.WaitForWorkflowStart(ctx, id)
	require.NoError(t, err)

	// Call the sidecar directly because the durabletask client retries
	// Unavailable until its deadline, which would hide the status code.
	sidecar := protos.NewTaskHubSidecarServiceClient(conn)
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err = sidecar.WaitForInstanceCompletion(waitCtx, &protos.GetInstanceRequest{InstanceId: string(id)})
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err), "got %v", err)
}
