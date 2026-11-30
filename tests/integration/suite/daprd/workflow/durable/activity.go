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

package durable

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(activity))
}

// activity runs an activity on a worker that advertises
// WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE, while daprd holds
// every result publish to the parent workflow. Its CompleteActivityTask call
// is answered only once the result is published.
type activity struct {
	workflow *workflow.Workflow
}

const activityPublishHold = 3 * time.Second

func (a *activity) Setup(t *testing.T) []framework.Option {
	a.workflow = workflow.New(t,
		workflow.WithClusteredDeployment(false),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ACTIVITY_PUBLISH_HOLD", activityPublishHold.String()))),
	)

	return []framework.Option{
		framework.WithProcesses(a.workflow),
	}
}

func (a *activity) Run(t *testing.T, ctx context.Context) {
	a.workflow.WaitUntilRunning(t, ctx)
	worker := a.workflow.ConnectRawWorker(t, ctx, protos.WorkerCapability_WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE)
	cl := a.workflow.ManagementClient(t, ctx)
	activities := worker.ServeOneActivity(ctx)
	id := workflow.StartWorkflow(t, ctx, cl, "durable-activity")
	wi := workflow.NextActivity(t, ctx, activities)

	var header metadata.MD
	start := time.Now()
	_, err := worker.Client().CompleteActivityTask(ctx, workflow.ActivityResult(wi), grpc.Header(&header))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), activityPublishHold, "the answer waits for the publish")
	assert.Equal(t, []string{"true"}, header.Get(todo.DurableHeader))

	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
}
