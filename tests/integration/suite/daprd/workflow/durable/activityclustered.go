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
	suite.Register(new(activityclustered))
}

// activityclustered runs two daprds under clustered deployment, with workers
// that advertise WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE, and
// sends the activity result to the daprd that did not dispatch the activity.
// The call must still be answered only once the owner published the result.
type activityclustered struct {
	workflow *workflow.Workflow
}

func (a *activityclustered) Setup(t *testing.T) []framework.Option {
	a.workflow = workflow.NewClustered(t, 2,
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ACTIVITY_PUBLISH_HOLD", activityPublishHold.String())),
	)

	return []framework.Option{
		framework.WithProcesses(a.workflow),
	}
}

func (a *activityclustered) Run(t *testing.T, ctx context.Context) {
	a.workflow.WaitUntilRunning(t, ctx)
	// The publish is held for longer than a daprd waits for running actor
	// calls when a new placement table arrives, so no table may still be on
	// its way.
	workers := a.workflow.ConnectRawWorkers(t, ctx, protos.WorkerCapability_WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE)
	cl := a.workflow.ManagementClient(t, ctx)
	activities := []<-chan *protos.WorkItem{workers[0].ServeOneActivity(ctx), workers[1].ServeOneActivity(ctx)}
	id := workflow.StartWorkflow(t, ctx, cl, "durable-activity-clustered")

	// The activity arrives on the stream of the daprd that dispatched it;
	// the result goes to the other one.
	var (
		wi       *protos.WorkItem
		nonOwner *workflow.RawWorker
	)
	select {
	case wi = <-activities[0]:
		nonOwner = workers[1]
	case wi = <-activities[1]:
		nonOwner = workers[0]
	case <-ctx.Done():
		require.FailNow(t, "no activity work item")
	}

	var header metadata.MD
	start := time.Now()
	_, err := nonOwner.Client().CompleteActivityTask(ctx, workflow.ActivityResult(wi), grpc.Header(&header))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), activityPublishHold, "the answer waits for the owner's publish")
	assert.Equal(t, []string{"true"}, header.Get(todo.DurableHeader))

	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
}
