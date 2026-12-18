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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/ptr"
)

func init() {
	suite.Register(new(retention))
}

// retention sends an event to a workflow whose app is stopped and completes
// the sender with the event still owed. Retention does not purge the sender
// while the event is owed. Once the app is back and the event delivered, the
// retention purge removes the sender's state.
type retention struct {
	workflow *workflow.Workflow
}

func (r *retention) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t,
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: wfpolicy
spec:
  workflow:
    stateRetentionPolicy:
      anyTerminal: "1s"
`)),
	)
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *retention) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)
	target := newParked(t, ctx, r.workflow, "sendevent-retention-app", "retention-target")
	w := r.workflow.ConnectRawWorker(t, ctx)
	cl := r.workflow.ManagementClient(t, ctx)

	sender := workflow.StartWorkflow(t, ctx, cl, "retention-sender")
	w.Answer(t, ctx, w.NextWorkflowItemFor(t, string(sender)),
		workflow.SendEventAction(0, "retention-target", "ping", `"never"`, &protos.TaskRouter{
			SourceAppID: r.workflow.Dapr().AppID(),
			TargetAppID: ptr.Of("sendevent-retention-app"),
		}),
		workflow.CompleteAction(1, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED))

	meta, err := cl.WaitForWorkflowCompletion(ctx, sender)
	require.NoError(t, err)
	require.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	time.Sleep(3 * time.Second)
	require.True(t, r.workflow.HasOutbox(t, ctx, string(sender)), "retention must not purge a sender that owes an event")

	assert.Equal(t, `"never"`, target.resume(t, ctx))
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.False(c, slices.ContainsFunc(r.workflow.DB().StateKeys(t, ctx), func(k string) bool {
			return strings.Contains(k, "||"+string(sender)+"||")
		}), "retention must purge the sender once its event is delivered")
	}, 30*time.Second, 100*time.Millisecond)
}
