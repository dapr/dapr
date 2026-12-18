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

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(completionmove))
}

// completionmove is the reproduction of dapr/dapr#11332. Activities run on
// daprd 0, and their worker reports their results to daprd 1, as a load
// balancer in front of the sidecars can. While the activities run, a worker
// connects to daprd 1 and placement moves about half of their keys to it.
// Every workflow must complete, and no activity runs twice: a result whose key
// moved is written as a report row on daprd 1, and daprd 0 takes it from
// there.
type completionmove struct {
	workflow *workflow.Workflow
}

func (c *completionmove) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.NewClustered(t, 2)
	return []framework.Option{framework.WithProcesses(c.workflow)}
}

func (c *completionmove) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	const instances = 24
	route := &workflow.RouteComplete{Other: c.workflow.DaprN(1).GRPCConn(t, ctx)}
	m := c.workflow.StartMovedActivities(t, ctx, route, instances)

	c.workflow.MoveKeys(t, ctx, 1)
	m.Release()

	m.WaitAllCompleted(t, ctx, 15*time.Second)
	assert.Equal(t, int32(instances), m.Ran(), "no activity may run again")
	c.workflow.AssertReportRows(t, ctx, 1)
}
