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

package loadbalance

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(legacymoveback))
}

// legacymoveback has a dispatching daprd whose activity waiters behave as a
// release-1.19 daprd's do (the test knob): they wait in its pending map and
// never read report rows. While the activities run, placement moves about
// half of their keys to daprd 1, a daprd of this version, where their
// results are reported. daprd 1 writes them as report rows and keeps a copy of
// each parked, which nothing on daprd 1 takes. When daprd 1's worker leaves,
// the keys move back, daprd 1's executor actors hand their copies to daprd 0,
// and every workflow completes without an activity running again.
type legacymoveback struct {
	workflow *workflow.Workflow
}

func (l *legacymoveback) Setup(t *testing.T) []framework.Option {
	appID := uuid.NewString()
	l.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID), daprd.WithExecOptions(
			exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK", "1"),
		)),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID)),
	)
	return []framework.Option{framework.WithProcesses(l.workflow)}
}

func (l *legacymoveback) Run(t *testing.T, ctx context.Context) {
	l.workflow.WaitUntilRunning(t, ctx)

	const instances = 32
	route := &workflow.RouteComplete{Other: l.workflow.DaprN(1).GRPCConn(t, ctx)}
	m := l.workflow.StartMovedActivities(t, ctx, route, instances)
	worker := l.workflow.MoveKeys(t, ctx, 1)
	m.Release()

	// Every report is answered: on daprd 0 for the keys that stayed, and as
	// report rows on daprd 1 for the ones that moved, whose workflows wait.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(instances), route.Answered.Load())
	}, 10*time.Second, 50*time.Millisecond)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, l.workflow.DaprN(1).Metrics(c, ctx).SumWithLabels(
			"dapr_runtime_workflow_completion_route_count", "route:report_row", "task_type:activity"))
	}, 10*time.Second, 100*time.Millisecond)

	// The moved keys' workflows wait: their dispatcher reads no rows.
	var waiting int
	for _, id := range m.IDs() {
		meta, err := m.Client().FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		if meta.GetRuntimeStatus() != protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED {
			waiting++
		}
	}
	require.Positive(t, waiting, "no workflow waits for a moved key's result")

	worker.Disconnect(t)
	m.WaitAllCompleted(t, ctx, 20*time.Second)
	assert.Equal(t, int32(instances), m.Ran(), "no activity may run again")
}
