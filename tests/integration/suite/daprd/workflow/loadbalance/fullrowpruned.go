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
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(fullrowpruned))
}

// fullrowpruned fills the report row of every key with earlier dispatches'
// reports, saved well before the activities were dispatched, before the keys
// move. Each dispatch whose key moved reads its row as its nudge stream opens
// and prunes what predates it, so the row has room for its own report when
// the result comes: no report is refused, no activity runs again.
type fullrowpruned struct {
	workflow *workflow.Workflow
}

func (f *fullrowpruned) Setup(t *testing.T) []framework.Option {
	f.workflow = workflow.NewClustered(t, 2)
	return []framework.Option{framework.WithProcesses(f.workflow)}
}

func (f *fullrowpruned) Run(t *testing.T, ctx context.Context) {
	f.workflow.WaitUntilRunning(t, ctx)

	const instances = 32
	route := &workflow.RouteComplete{Other: f.workflow.DaprN(1).GRPCConn(t, ctx), DropFailed: true}
	m := f.workflow.StartMovedActivities(t, ctx, route, instances)

	earlier := time.Now().Add(-time.Minute)
	for _, id := range m.IDs() {
		var full report.Row
		for i := range 4 {
			b, err := proto.Marshal(&protos.ActivityResponse{
				InstanceId:      string(id),
				Result:          wrapperspb.String(`"earlier ` + strconv.Itoa(i) + `"`),
				CompletionToken: "earlier-" + strconv.Itoa(i),
			})
			require.NoError(t, err)
			full.Reports = append(full.Reports, report.Report{Response: b, SavedMs: earlier.UnixMilli() + int64(i)})
		}
		f.workflow.WriteReportRow(t, ctx, id, full)
	}

	activityType := f.workflow.ActivityActorType(0)
	before, _ := f.workflow.DaprN(0).ActiveActorCount(t, ctx, activityType)
	f.workflow.MoveKeys(t, ctx, 1)
	// The moved keys' dispatches read their rows as their streams open, and
	// prune the earlier reports.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := f.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		var pruned int
		for _, id := range m.IDs() {
			if row := f.workflow.ReadReportRow(t, ctx, id); row != nil && len(row.Reports) == 0 {
				pruned++
			}
		}
		assert.GreaterOrEqual(c, pruned, before-n)
	}, 10*time.Second, 100*time.Millisecond)
	m.Release()

	m.WaitAllCompleted(t, ctx, 15*time.Second)
	f.workflow.AssertReportRows(t, ctx, 1)
	assert.Equal(t, int32(instances), m.Ran(), "no report refused, no activity run again")
}
