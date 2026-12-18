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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/kit/ptr"
)

func init() {
	suite.Register(new(continueAsNewHeld))
	suite.Register(new(continueAsNewTimeout))
}

// continueAsNewHeld sends an event to a workflow whose app is stopped, then
// continues as new. The ContinueAsNew waits while the event is owed, and the
// new generation starts once the app runs again and the event is delivered.
type continueAsNewHeld struct {
	workflow *workflow.Workflow
}

func (c *continueAsNewHeld) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t)
	return []framework.Option{framework.WithProcesses(c.workflow)}
}

func (c *continueAsNewHeld) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)
	target := newParked(t, ctx, c.workflow, "sendevent-can-app", "can-target")
	w := c.workflow.ConnectRawWorker(t, ctx)
	cl := c.workflow.ManagementClient(t, ctx)

	sender := startAndSend(t, ctx, c.workflow, w, cl, "can-sender", "can-target", "sendevent-can-app")

	// The engine runs the new generation in the same turn as the
	// ContinueAsNew; dapr then refuses to save that turn while the event is
	// owed.
	for {
		err := respond(ctx, w, w.NextWorkflowItemFor(t, string(sender)))
		if err != nil && strings.Contains(err.Error(), "continue-as-new waits for 1 sent event(s)") {
			break
		}
	}
	require.True(t, c.workflow.HasOutbox(t, ctx, string(sender)))

	// Retried turns keep the sender's lock busy, so they are answered while
	// the target app starts again.
	saved := make(chan struct{})
	go func() {
		for wi := range w.Items() {
			if wi.GetWorkflowRequest().GetInstanceId() == string(sender) &&
				respond(ctx, w, wi) == nil && startsGeneration2(wi) {
				close(saved)
				return
			}
		}
	}()

	assert.JSONEq(t, `"owed"`, target.resume(t, ctx))
	select {
	case <-saved:
	case <-time.After(30 * time.Second):
		require.Fail(t, "the ContinueAsNew was not saved after the event was delivered")
	}
}

// continueAsNewTimeout sends an event to an app that never runs, then
// continues as new. Once the event is owed for longer than
// DAPR_WORKFLOW_SEND_EVENT_TIMEOUT, the workflow is terminated and the event
// stays owed.
type continueAsNewTimeout struct {
	workflow *workflow.Workflow
}

func (c *continueAsNewTimeout) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t, workflow.WithDaprdOptions(0,
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_SEND_EVENT_TIMEOUT", "2s")),
	))
	return []framework.Option{framework.WithProcesses(c.workflow)}
}

func (c *continueAsNewTimeout) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)
	w := c.workflow.ConnectRawWorker(t, ctx)
	cl := c.workflow.ManagementClient(t, ctx)

	sender := startAndSend(t, ctx, c.workflow, w, cl, "can-timeout-sender", "can-timeout-target", "sendevent-ghost-app")

	// Every retried turn asks again to continue as new. The terminate saved
	// after the timeout wins over it.
	done := make(chan *protos.WorkflowMetadata, 1)
	go func() {
		meta, _ := cl.WaitForWorkflowCompletion(ctx, sender)
		done <- meta
	}()
	var meta *protos.WorkflowMetadata
	for meta == nil {
		select {
		case meta = <-done:
		case wi := <-w.Items():
			if wi.GetWorkflowRequest().GetInstanceId() == string(sender) {
				_ = respond(ctx, w, wi)
			}
		case <-ctx.Done():
			require.Fail(t, "the workflow was not terminated")
		}
	}
	require.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_TERMINATED, meta.GetRuntimeStatus())
	assert.Contains(t, meta.GetOutput().GetValue(), "was not delivered within 2s")
	assert.True(t, c.workflow.HasOutbox(t, ctx, string(sender)), "the event stays owed after the termination")
}

// startAndSend starts instance id, sends one event from its first turn and
// continues it with a timer, so the next turn can ask to continue as new.
func startAndSend(t *testing.T, ctx context.Context, wf *workflow.Workflow, w *workflow.RawWorker, cl *client.TaskHubGrpcClient, id, target, targetApp string) api.InstanceID {
	t.Helper()
	sender := workflow.StartWorkflow(t, ctx, cl, id)
	w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(sender)),
		workflow.SendEventAction(0, target, "ping", `"owed"`, &protos.TaskRouter{
			SourceAppID: wf.Dapr().AppID(),
			TargetAppID: ptr.Of(targetApp),
		}),
		&protos.WorkflowAction{Id: 1, WorkflowActionType: &protos.WorkflowAction_CreateTimer{CreateTimer: &protos.CreateTimerAction{
			FireAt: timestamppb.New(time.Now().Add(time.Second)),
		}}},
	)
	return sender
}

func canAction() *protos.WorkflowAction {
	return &protos.WorkflowAction{
		Id: 2,
		WorkflowActionType: &protos.WorkflowAction_CompleteWorkflow{CompleteWorkflow: &protos.CompleteWorkflowAction{
			WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_CONTINUED_AS_NEW,
			Result:         wrapperspb.String(`"gen2"`),
		}},
	}
}

// respond answers a sender turn: the first generation continues as new and
// the second one waits. It returns the error of the completion call, which
// reports a turn dapr did not save.
func respond(ctx context.Context, w *workflow.RawWorker, wi *protos.WorkItem) error {
	var actions []*protos.WorkflowAction
	if !startsGeneration2(wi) {
		actions = []*protos.WorkflowAction{canAction()}
	}
	_, err := w.Client().CompleteWorkflowTask(ctx, &protos.WorkflowResponse{
		InstanceId:      wi.GetWorkflowRequest().GetInstanceId(),
		CompletionToken: wi.GetCompletionToken(),
		Actions:         actions,
	})
	return err
}

// startsGeneration2 reports whether wi runs the generation canAction starts.
func startsGeneration2(wi *protos.WorkItem) bool {
	for _, e := range wi.GetWorkflowRequest().GetNewEvents() {
		if e.GetExecutionStarted().GetInput().GetValue() == `"gen2"` {
			return true
		}
	}
	return false
}
