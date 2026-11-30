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
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(&activity{activityCase{waitsForSave: true}})
	suite.Register(&activitynowait{activityCase{waitsForSave: false}})
}

// activity runs an activity on a worker that advertises
// WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE, while daprd holds
// every result publish to the parent workflow. Its CompleteActivityTask call is
// answered only once the result is published.
type activity struct{ activityCase }

// activitynowait runs the same activity on a worker that does not
// advertise the capability. Its CompleteActivityTask call is answered before
// the publish, as before.
type activitynowait struct{ activityCase }

type activityCase struct {
	waitsForSave bool
	workflow     *workflow.Workflow
}

const activityPublishHold = 3 * time.Second

func (r *activityCase) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t,
		workflow.WithClusteredDeployment(false),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_ACTIVITY_PUBLISH_HOLD", activityPublishHold.String()))),
	)

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *activityCase) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)
	var caps []protos.WorkerCapability
	if r.waitsForSave {
		caps = append(caps, protos.WorkerCapability_WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE)
	}
	worker := r.workflow.ConnectRawWorker(t, ctx, caps...)
	thub := worker.Client()
	cl := r.workflow.ManagementClient(t, ctx)

	// The workflow schedules one activity and completes once its result is
	// in its history. Its turns are answered on their own goroutine, so that
	// a result publish waiting for a turn never waits for this test.
	activities := make(chan *protos.WorkItem, 1)
	go func() {
		for wi := range worker.Items() {
			if wi.GetActivityRequest() != nil {
				activities <- wi
				continue
			}
			wr := wi.GetWorkflowRequest()
			resp := &protos.WorkflowResponse{InstanceId: wr.GetInstanceId(), CompletionToken: wi.GetCompletionToken()}
			var scheduled, completed bool
			for _, e := range append(wr.GetPastEvents(), wr.GetNewEvents()...) {
				scheduled = scheduled || e.GetTaskScheduled() != nil
				completed = completed || e.GetTaskCompleted() != nil
			}
			switch {
			case !scheduled:
				resp.Actions = append(resp.Actions, &protos.WorkflowAction{
					WorkflowActionType: &protos.WorkflowAction_ScheduleTask{ScheduleTask: &protos.ScheduleTaskAction{Name: "act"}},
				})
			case completed:
				resp = workflow.CompletedResponse(wi)
			}
			//nolint:errcheck
			thub.CompleteWorkflowTask(ctx, resp)
		}
	}()

	id := workflow.StartWorkflow(t, ctx, cl, "durable-activity")

	var wi *protos.WorkItem
	select {
	case wi = <-activities:
	case <-ctx.Done():
		require.FailNow(t, "no activity work item")
	}
	ar := wi.GetActivityRequest()

	var header metadata.MD
	start := time.Now()
	_, err := thub.CompleteActivityTask(ctx, &protos.ActivityResponse{
		InstanceId:      ar.GetWorkflowInstance().GetInstanceId(),
		TaskId:          ar.GetTaskId(),
		Result:          wrapperspb.String(`"ok"`),
		CompletionToken: wi.GetCompletionToken(),
	}, grpc.Header(&header))
	require.NoError(t, err)
	if r.waitsForSave {
		assert.GreaterOrEqual(t, time.Since(start), activityPublishHold, "the answer waits for the publish")
		assert.Equal(t, []string{"true"}, header.Get(todo.DurableHeader))
	} else {
		assert.Less(t, time.Since(start), activityPublishHold, "the answer does not wait for the publish")
		assert.Empty(t, header.Get(todo.DurableHeader))
	}

	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
}
