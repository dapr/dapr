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

package sendevent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/ptr"
)

func init() {
	suite.Register(&delayed{fastPath: true})
	suite.Register(&delayedNoFastPath{delayed{fastPath: false}})
}

// delayed sends an event to a workflow whose app is stopped. The sender then
// completes with a timer that never fired, with the event still owed, and a
// purge is refused. Once the app runs again, the event-notify reminder
// delivers the event.
type delayed struct {
	fastPath bool
	workflow *workflow.Workflow
}

// delayedNoFastPath is delayed with the fast path off.
type delayedNoFastPath struct {
	delayed
}

const lateAppID = "sendevent-late-app"

func (d *delayed) Setup(t *testing.T) []framework.Option {
	d.workflow = workflow.New(t, workflow.WithFastPath(d.fastPath))
	return []framework.Option{framework.WithProcesses(d.workflow)}
}

func (d *delayed) Run(t *testing.T, ctx context.Context) {
	d.workflow.WaitUntilRunning(t, ctx)
	target := newParked(t, ctx, d.workflow, lateAppID, "delayed-target")
	w := d.workflow.ConnectRawWorker(t, ctx)
	cl := d.workflow.ManagementClient(t, ctx)

	sender := workflow.StartWorkflow(t, ctx, cl, "delayed-sender")
	w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(sender)),
		workflow.SendEventAction(0, "delayed-target", "ping", `"late"`, &protos.TaskRouter{
			SourceAppID: d.workflow.Dapr().AppID(),
			TargetAppID: ptr.Of(lateAppID),
		}),
		&protos.WorkflowAction{Id: 1, WorkflowActionType: &protos.WorkflowAction_CreateTimer{CreateTimer: &protos.CreateTimerAction{
			FireAt: timestamppb.New(time.Now().Add(time.Second)),
		}}},
	)
	w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(sender)),
		&protos.WorkflowAction{Id: 2, WorkflowActionType: &protos.WorkflowAction_CreateTimer{CreateTimer: &protos.CreateTimerAction{
			FireAt: timestamppb.New(time.Now().Add(time.Hour)),
		}}},
		workflow.CompleteAction(3, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED))

	meta, err := cl.WaitForWorkflowCompletion(ctx, sender)
	require.NoError(t, err)
	require.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	require.True(t, d.workflow.HasOutbox(t, ctx, string(sender)), "the event is still owed after completion")
	require.ErrorContains(t, cl.PurgeWorkflowState(ctx, sender), api.ErrNotCompleted.Error(), "a purge must not drop an event still owed")

	// The restart stops the delivery started after the save, so only the
	// event-notify reminder, kept at completion, is left to deliver the event.
	d.workflow.Dapr().Restart(t, ctx)
	d.workflow.ConnectRawWorker(t, ctx)
	cl = d.workflow.ManagementClient(t, ctx)

	assert.JSONEq(t, `"late"`, target.resume(t, ctx))

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.False(c, d.workflow.HasOutbox(c, ctx, string(sender)))
	}, 20*time.Second, 100*time.Millisecond)
	require.NoError(t, cl.PurgeWorkflowState(ctx, sender))
}
