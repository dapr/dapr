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
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(oldworkerrefused))
}

// oldworkerrefused has a worker that drops a report whose call failed, as
// workers without the report-retry fix do, and keys whose report rows are
// full of other dispatches' reports, saved since the dispatches started, so
// that they cannot be pruned as earlier ones. The results of the activities
// whose keys moved do not fit their rows. Each is answered OK and recorded as
// a refusal with its completion token, whatever the worker would do with a
// failed call, and the dispatch it belongs to fails its wait on it: the
// engine abandons the work item, and the workflow's janitor (its period
// shortened here) runs the activity again, rather than the dispatch waiting
// for ever. Every workflow completes, with no row cleared by hand.
type oldworkerrefused struct {
	workflow *workflow.Workflow
}

func (o *oldworkerrefused) Setup(t *testing.T) []framework.Option {
	o.workflow = workflow.NewClustered(t, 2, daprd.WithExecOptions(
		exec.WithEnvVars(t, "DAPR_WORKFLOW_JANITOR_PERIOD", "2s"),
	))
	return []framework.Option{framework.WithProcesses(o.workflow)}
}

func (o *oldworkerrefused) Run(t *testing.T, ctx context.Context) {
	o.workflow.WaitUntilRunning(t, ctx)

	const instances = 12
	route := &workflow.RouteComplete{Other: o.workflow.DaprN(1).GRPCConn(t, ctx), DropFailed: true}
	m := o.workflow.StartMovedActivities(t, ctx, route, instances)
	o.workflow.MoveKeys(t, ctx, 1)

	// Four other dispatches' reports fill each row.
	for _, id := range m.IDs() {
		var full report.Row
		for i := range 4 {
			b, err := proto.Marshal(&protos.ActivityResponse{
				InstanceId:      string(id),
				Result:          wrapperspb.String(`"other ` + strconv.Itoa(i) + `"`),
				CompletionToken: "other-" + strconv.Itoa(i),
			})
			require.NoError(t, err)
			full.Reports = append(full.Reports, report.Report{Response: b, SavedMs: time.Now().UnixMilli() + int64(i)})
		}
		o.workflow.WriteReportRow(t, ctx, id, full)
	}

	m.Release()
	m.WaitAllCompleted(t, ctx, 25*time.Second)
	assert.Greater(t, m.Ran(), int32(instances), "no activity ran again")
}
