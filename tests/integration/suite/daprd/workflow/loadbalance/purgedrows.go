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
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(purgedrows))
}

// purgedrows leaves a report row, saved before the purge, for the activity of
// each of three completed instances, as a duplicate report that no dispatch
// took leaves it. Without ActorStateTTL rows do not expire: a plain purge and
// a force purge each delete their instance's row; the instance not purged
// keeps its own.
type purgedrows struct {
	workflow *workflow.Workflow
}

func (p *purgedrows) Setup(t *testing.T) []framework.Option {
	p.workflow = workflow.NewClustered(t, 1)
	return []framework.Option{framework.WithProcesses(p.workflow)}
}

func (p *purgedrows) Run(t *testing.T, ctx context.Context) {
	p.workflow.WaitUntilRunning(t, ctx)

	reg := p.workflow.RegistryN(0)
	require.NoError(t, reg.AddWorkflowN("purged", func(ctx *task.WorkflowContext) (any, error) {
		var out string
		err := ctx.CallActivity("act").Await(&out)
		return out, err
	}))
	require.NoError(t, reg.AddActivityN("act", func(task.ActivityContext) (any, error) {
		return "done", nil
	}))
	cl := p.workflow.BackendClientN(t, ctx, 0)

	ids := make([]api.InstanceID, 3)
	for i := range ids {
		id, err := cl.ScheduleNewWorkflow(ctx, "purged")
		require.NoError(t, err)
		_, err = cl.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		ids[i] = id
		p.workflow.WriteReportRow(t, ctx, id, report.Row{Reports: []report.Report{{
			Response: workflow.OtherDispatchReport(t, id),
			SavedMs:  time.Now().Add(-time.Minute).UnixMilli(),
		}}})
	}

	require.NoError(t, cl.PurgeWorkflowState(ctx, ids[0]))
	require.NoError(t, cl.PurgeWorkflowState(ctx, ids[1], api.WithForcePurge(true)))

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Nil(c, p.workflow.ReadReportRow(t, ctx, ids[0]), "plain purge")
		assert.Nil(c, p.workflow.ReadReportRow(t, ctx, ids[1]), "force purge")
	}, 10*time.Second, 50*time.Millisecond)
	assert.NotNil(t, p.workflow.ReadReportRow(t, ctx, ids[2]), "not purged")
}
