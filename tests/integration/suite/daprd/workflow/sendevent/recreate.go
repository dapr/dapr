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

	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/ptr"
)

func init() {
	suite.Register(new(recreate))
}

// recreate completes a sender with an event still owed to an app that does
// not exist. Recreating the workflow under the same ID resets its state,
// which drops the owed event.
type recreate struct {
	workflow *workflow.Workflow
}

func (r *recreate) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t)
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *recreate) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)
	w := r.workflow.ConnectRawWorker(t, ctx)
	cl := r.workflow.ManagementClient(t, ctx)

	sender := workflow.StartWorkflow(t, ctx, cl, "recreate-sender")
	w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(sender)),
		workflow.SendEventAction(0, "recreate-target", "ping", `"never"`, &protos.TaskRouter{
			SourceAppID: r.workflow.Dapr().AppID(),
			TargetAppID: ptr.Of("sendevent-recreate-ghost-app"),
		}),
		workflow.CompleteAction(1, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED))

	meta, err := cl.WaitForWorkflowCompletion(ctx, sender)
	require.NoError(t, err)
	require.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	require.True(t, r.workflow.HasOutbox(t, ctx, string(sender)), "the event is still owed at completion")

	require.Equal(t, sender, workflow.StartWorkflow(t, ctx, cl, string(sender)))
	w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(sender)),
		workflow.CompleteAction(0, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED))

	meta, err = cl.WaitForWorkflowCompletion(ctx, sender)
	require.NoError(t, err)
	require.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	require.False(t, r.workflow.HasOutbox(t, ctx, string(sender)), "recreating the workflow drops the owed event")
}
