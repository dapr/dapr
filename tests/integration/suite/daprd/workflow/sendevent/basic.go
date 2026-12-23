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
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(basic))
}

// basic sends an event from one workflow to another in the same app and to
// itself. Both receive it as an external event, and the sender's outbox is
// emptied once they have.
type basic struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
}

func (b *basic) Setup(t *testing.T) []framework.Option {
	b.logline = logline.New(t, logline.WithCaptureAll())
	b.workflow = workflow.New(t,
		workflow.WithDaprdOptions(0,
			daprd.WithExecOptions(exec.WithStdout(b.logline.Stdout()), exec.WithStderr(b.logline.Stderr())),
		),
	)
	return []framework.Option{framework.WithProcesses(b.logline, b.workflow)}
}

func (b *basic) Run(t *testing.T, ctx context.Context) {
	b.workflow.WaitUntilRunning(t, ctx)
	w := b.workflow.ConnectRawWorker(t, ctx)
	cl := b.workflow.ManagementClient(t, ctx)

	t.Run("to another workflow", func(t *testing.T) {
		target := workflow.StartWorkflow(t, ctx, cl, "basic-target")
		w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(target)))

		sender := workflow.StartWorkflow(t, ctx, cl, "basic-sender")
		w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(sender)),
			workflow.SendEventAction(0, string(target), "ping", `"hello"`, nil),
			workflow.CompleteAction(1, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED),
		)

		wi := w.NextWorkflowItemFor(t, string(target))
		ev := workflow.RaisedEvents(wi)
		require.Len(t, ev, 1)
		assert.Equal(t, "ping", ev[0].GetName())
		assert.JSONEq(t, `"hello"`, ev[0].GetInput().GetValue())
		w.Answer(t, ctx, wi, workflow.CompleteAction(0, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED))

		for _, id := range []api.InstanceID{sender, target} {
			meta, err := cl.WaitForWorkflowCompletion(ctx, id)
			require.NoError(t, err)
			assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
		}
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.False(c, b.workflow.HasOutbox(c, ctx, string(sender)))
		}, 10*time.Second, 50*time.Millisecond)
	})

	t.Run("to itself", func(t *testing.T) {
		self := workflow.StartWorkflow(t, ctx, cl, "basic-self")
		w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(self)), workflow.SendEventAction(0, string(self), "ping", `"me"`, nil))

		wi := w.NextWorkflowItemFor(t, string(self))
		ev := workflow.RaisedEvents(wi)
		require.Len(t, ev, 1)
		assert.JSONEq(t, `"me"`, ev[0].GetInput().GetValue())
		w.Answer(t, ctx, wi, workflow.CompleteAction(1, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED))

		meta, err := cl.WaitForWorkflowCompletion(ctx, self)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.False(c, b.workflow.HasOutbox(c, ctx, string(self)))
		}, 10*time.Second, 50*time.Millisecond)
	})

	t.Run("to a workflow that does not exist", func(t *testing.T) {
		sender := workflow.StartWorkflow(t, ctx, cl, "basic-lost")
		w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(sender)),
			workflow.SendEventAction(0, "basic-nobody", "ping", `"lost"`, nil),
			workflow.CompleteAction(1, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED),
		)

		meta, err := cl.WaitForWorkflowCompletion(ctx, sender)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.False(c, b.workflow.HasOutbox(c, ctx, string(sender)), "an event for a missing workflow is dropped")
			// The row is empty because the delivery dropped the event, not
			// because the send was never recorded.
			assert.True(c, bytes.Contains(b.logline.StdoutBuffer(), []byte("dropping event 'ping' sent to workflow 'basic-nobody'")))
		}, 10*time.Second, 50*time.Millisecond)
	})
}
