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
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(tokenlessmove))
}

// tokenlessmove is completionmove with a worker that sends its results without
// their completion token, as the JS worker does. The key's owner writes no
// such result to a row: it pushes it on the nudge streams attached as it
// comes, and a dispatch that may have missed it runs its activity again. So
// the results go out once every moved key's stream is open, and no activity
// runs again.
type tokenlessmove struct {
	workflow *workflow.Workflow
}

func (c *tokenlessmove) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.NewClustered(t, 2)
	return []framework.Option{framework.WithProcesses(c.workflow)}
}

func (c *tokenlessmove) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	const instances = 24
	route := &workflow.RouteComplete{Other: c.workflow.DaprN(1).GRPCConn(t, ctx), DropToken: true}
	m := c.workflow.StartMovedActivities(t, ctx, route, instances)

	activities := c.workflow.ActivityActorType(0)
	before, _ := c.workflow.DaprN(0).ActiveActorCount(t, ctx, activities)
	c.workflow.MoveKeys(t, ctx, 1)
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		left, _ := c.workflow.DaprN(0).ActiveActorCount(col, ctx, activities)
		streams, _ := c.workflow.DaprN(1).ActiveActorCount(col, ctx, c.workflow.ExecutorActorType(1))
		assert.Equal(col, before-left, streams, "every moved key's nudge stream is open")
	}, 10*time.Second, 10*time.Millisecond)
	m.Release()

	m.WaitAllCompleted(t, ctx, 15*time.Second)
	assert.Equal(t, int32(instances), m.Ran(), "no activity may run again")
	c.workflow.AssertTokenlessPushed(t, ctx, 1)
}
