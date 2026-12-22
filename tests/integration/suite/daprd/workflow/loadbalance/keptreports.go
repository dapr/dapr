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
	"google.golang.org/protobuf/proto"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(keptreports))
}

// keptreports puts, in the report row of each activity's key, the report of
// another dispatch of the same task, as a dispatch on another daprd (a rerun,
// or the next generation after continue-as-new) leaves while this one waits.
// The keys move, and each waiting dispatch takes its own result from its row.
// Nudges carry no report, so each dispatch reads its row, where the other
// dispatch's report, saved later, is offered to its engine first and
// discarded. A dispatch may take only its own report out of a row: the other
// dispatch's report must still be there afterwards, for that dispatch.
type keptreports struct {
	workflow *workflow.Workflow
}

func (k *keptreports) Setup(t *testing.T) []framework.Option {
	k.workflow = workflow.NewClustered(t, 2,
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_NUDGES", "empty")))
	return []framework.Option{framework.WithProcesses(k.workflow)}
}

func (k *keptreports) Run(t *testing.T, ctx context.Context) {
	k.workflow.WaitUntilRunning(t, ctx)

	const instances = 32
	route := &workflow.RouteComplete{Other: k.workflow.DaprN(1).GRPCConn(t, ctx)}
	m := k.workflow.StartMovedActivities(t, ctx, route, instances)
	k.workflow.MoveKeys(t, ctx, 1)

	for _, id := range m.IDs() {
		k.workflow.WriteReportRow(t, ctx, id, report.Row{Reports: []report.Report{{
			Response: workflow.OtherDispatchReport(t, id),
			SavedMs:  time.Now().Add(time.Minute).UnixMilli(),
		}}})
	}

	m.Release()
	m.WaitAllCompleted(t, ctx, 15*time.Second)
	k.workflow.AssertReportRows(t, ctx, 1)
	read, pushed := k.workflow.RowReads(t, ctx)
	assert.Positive(t, read)
	assert.Zero(t, pushed)

	// A dispatch removes the report it took after the workflow has it.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range m.IDs() {
			row := k.workflow.ReadReportRow(t, ctx, id)
			if !assert.NotNil(c, row, id) {
				continue
			}
			kept := make([]string, 0, len(row.Reports))
			for _, r := range row.Reports {
				var resp protos.ActivityResponse
				require.NoError(t, proto.Unmarshal(r.Response, &resp))
				kept = append(kept, resp.GetCompletionToken())
			}
			assert.Equal(c, []string{"another-dispatch"}, kept, id)
		}
	}, 10*time.Second, 100*time.Millisecond)
}
