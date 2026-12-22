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

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
)

func init() {
	suite.Register(new(completionmovettl))
}

// completionmovettl is completionmove with ActorStateTTL on, on an actor
// state store that honours a TTL. The report rows of moved results have no
// TTL all the same, and a purge deletes them.
type completionmovettl struct {
	workflow *workflow.Workflow
}

func (c *completionmovettl) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.NewClustered(t, 2, daprd.WithFeatureEnabled(t, "ActorStateTTL"))
	return []framework.Option{framework.WithProcesses(c.workflow)}
}

func (c *completionmovettl) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	const instances = 24
	route := &workflow.RouteComplete{Other: c.workflow.DaprN(1).GRPCConn(t, ctx)}
	m := c.workflow.StartMovedActivities(t, ctx, route, instances)

	c.workflow.MoveKeys(t, ctx, 1)
	m.Release()

	m.WaitAllCompleted(t, ctx, 15*time.Second)
	assert.Equal(t, int32(instances), m.Ran(), "no activity may run again")
	c.workflow.AssertReportRows(t, ctx, 1)

	var rows []api.InstanceID
	for _, id := range m.IDs() {
		if expires, found := c.workflow.ReportRowExpires(t, ctx, id); found {
			assert.False(t, expires, "the row of %s has a TTL", id)
			rows = append(rows, id)
		}
	}
	require.NotEmpty(t, rows, "no moved result was written as a row")

	cl := c.workflow.BackendClientN(t, ctx, 0)
	require.NoError(t, cl.PurgeWorkflowState(ctx, rows[0]))
	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		_, found := c.workflow.ReportRowExpires(t, ctx, rows[0])
		assert.False(col, found)
	}, 10*time.Second, 50*time.Millisecond, "the purge deletes the row")
}
