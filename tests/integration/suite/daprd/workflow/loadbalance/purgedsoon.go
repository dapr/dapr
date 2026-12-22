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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(purgedsoon))
}

// purgedsoon purges two completed instances whose report rows hold a report
// saved moments before, as a duplicate of the last result leaves when a
// workflow is purged as soon as it completes. The purge cannot tell such a
// report from one of an instance created again under the same ID, so it
// leaves the rows, and reads them again once the clock skew it allows has
// passed (shortened here). Then it deletes the row of the
// instance that is still gone, and keeps the row of the one created again.
// The instance created again is purged first: rows are read again in purge
// order, so the deletion of the other's row shows that its row was read
// again too.
type purgedsoon struct {
	workflow *workflow.Workflow
}

const purgedSoonRecheck = 2 * time.Second

func (p *purgedsoon) Setup(t *testing.T) []framework.Option {
	p.workflow = workflow.NewClustered(t, 1, daprd.WithExecOptions(
		exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_REPORT_ROW_RECHECK", purgedSoonRecheck.String()),
	))
	return []framework.Option{framework.WithProcesses(p.workflow)}
}

func (p *purgedsoon) Run(t *testing.T, ctx context.Context) {
	p.workflow.WaitUntilRunning(t, ctx)

	reg := p.workflow.RegistryN(0)
	require.NoError(t, reg.AddWorkflowN("purgedsoon", func(ctx *task.WorkflowContext) (any, error) {
		var out string
		err := ctx.CallActivity("act").Await(&out)
		return out, err
	}))
	require.NoError(t, reg.AddActivityN("act", func(task.ActivityContext) (any, error) {
		return "done", nil
	}))
	cl := p.workflow.BackendClientN(t, ctx, 0)

	gone, again := api.InstanceID("purgedsoon-gone"), api.InstanceID("purgedsoon-again")
	for _, id := range []api.InstanceID{again, gone} {
		_, err := cl.ScheduleNewWorkflow(ctx, "purgedsoon", api.WithInstanceID(id))
		require.NoError(t, err)
		_, err = cl.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		p.workflow.WriteReportRow(t, ctx, id, report.Row{Reports: []report.Report{{
			Response: workflow.OtherDispatchReport(t, id),
			SavedMs:  time.Now().UnixMilli(),
		}}})
		require.NoError(t, cl.PurgeWorkflowState(ctx, id))
		if id == again {
			_, err = cl.ScheduleNewWorkflow(ctx, "purgedsoon", api.WithInstanceID(again))
			require.NoError(t, err)
		}
	}

	assert.NotNil(t, p.workflow.ReadReportRow(t, ctx, gone), "left by the purge itself")
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Nil(c, p.workflow.ReadReportRow(t, ctx, gone))
	}, 10*time.Second, 100*time.Millisecond, "deleted once read again")
	assert.NotNil(t, p.workflow.ReadReportRow(t, ctx, again), "kept for the instance created again")
}
