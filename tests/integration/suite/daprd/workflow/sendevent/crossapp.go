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

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/ptr"
)

func init() {
	suite.Register(new(crossapp))
}

// crossapp sends an event to a workflow of another app.
type crossapp struct {
	workflow *workflow.Workflow
}

func (c *crossapp) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t, workflow.WithDaprds(2))
	return []framework.Option{framework.WithProcesses(c.workflow)}
}

func (c *crossapp) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)
	senderW := c.workflow.ConnectRawWorkerN(t, ctx, 0)
	targetW := c.workflow.ConnectRawWorkerN(t, ctx, 1)

	target := workflow.StartWorkflow(t, ctx, c.workflow.ManagementClientN(t, ctx, 1), "crossapp-target")
	targetW.Answer(t, ctx, targetW.NextWorkflowItemFor(t, string(target)))

	cl := c.workflow.ManagementClientN(t, ctx, 0)
	sender := workflow.StartWorkflow(t, ctx, cl, "crossapp-sender")
	senderW.Answer(t, ctx, senderW.NextWorkflowItemFor(t, string(sender)),
		workflow.SendEventAction(0, string(target), "ping", `"over"`, &protos.TaskRouter{
			SourceAppID: c.workflow.DaprN(0).AppID(),
			TargetAppID: ptr.Of(c.workflow.DaprN(1).AppID()),
		}),
		workflow.CompleteAction(1, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED),
	)

	wi := targetW.NextWorkflowItemFor(t, string(target))
	ev := workflow.RaisedEvents(wi)
	require.Len(t, ev, 1)
	assert.JSONEq(t, `"over"`, ev[0].GetInput().GetValue())
	targetW.Answer(t, ctx, wi, workflow.CompleteAction(0, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED))

	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		assert.False(col, c.workflow.HasOutbox(col, ctx, string(sender)))
	}, 10*time.Second, 50*time.Millisecond)
}
