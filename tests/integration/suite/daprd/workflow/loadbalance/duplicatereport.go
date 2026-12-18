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
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(duplicatereport))
}

// duplicatereport is completionmove with every result reported twice. Both
// reports are answered, and each workflow records one result.
type duplicatereport struct {
	workflow *workflow.Workflow
}

func (d *duplicatereport) Setup(t *testing.T) []framework.Option {
	d.workflow = workflow.NewClustered(t, 2)
	return []framework.Option{framework.WithProcesses(d.workflow)}
}

func (d *duplicatereport) Run(t *testing.T, ctx context.Context) {
	d.workflow.WaitUntilRunning(t, ctx)

	const instances = 12
	other := d.workflow.DaprN(1).GRPCConn(t, ctx)
	route := &workflow.RouteComplete{Other: other, Duplicate: other}
	m := d.workflow.StartMovedActivities(t, ctx, route, instances)

	d.workflow.MoveKeys(t, ctx, 1)
	m.Release()

	m.WaitAllCompleted(t, ctx, 15*time.Second)
	// A workflow completes on the first of its two reports: wait for both.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(instances), route.Answered.Load()+route.Failed.Load())
	}, 10*time.Second, 50*time.Millisecond)
	assert.Equal(t, int32(instances), m.Ran(), "no activity may run again")
	assert.Zero(t, route.Failed.Load(), "every report is answered")
	for _, id := range m.IDs() {
		var completed int
		for _, e := range fworkflow.ReadHistoryEvents(t, ctx, d.workflow.DB(), string(id)) {
			if e.GetTaskCompleted() != nil {
				completed++
			}
		}
		assert.Equal(t, 1, completed, id)
	}
}
