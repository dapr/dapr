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
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(ownergone))
}

// ownergone moves the keys of running activities to daprd 2, sends their
// results to daprd 1, which forwards them to daprd 2, and then kills daprd 2.
// Kept in daprd 2's memory, those results would die with it; written as report
// rows, they reach daprd 0, which dispatched the activities, and every
// workflow completes with no activity run twice. No daprd sends nudges, so
// daprd 0 has none of the results before daprd 2 dies: it reads them from the
// rows after.
type ownergone struct {
	workflow *workflow.Workflow
}

func (o *ownergone) Setup(t *testing.T) []framework.Option {
	o.workflow = workflow.NewClustered(t, 3,
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_NUDGES", "none")))
	return []framework.Option{framework.WithProcesses(o.workflow)}
}

func (o *ownergone) Run(t *testing.T, ctx context.Context) {
	o.workflow.WaitUntilRunning(t, ctx)

	const instances = 24
	route := &workflow.RouteComplete{Other: o.workflow.DaprN(1).GRPCConn(t, ctx)}
	m := o.workflow.StartMovedActivities(t, ctx, route, instances)

	o.workflow.MoveKeys(t, ctx, 2)
	m.Release()

	// Every result was answered, so the ones whose key moved to daprd 2 are
	// with it: written as rows, where before report rows they were kept in
	// its memory.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(instances), route.Answered.Load())
	}, 10*time.Second, 10*time.Millisecond)
	assert.Zero(t, route.Failed.Load())
	read, pushed := o.workflow.RowReads(t, ctx)
	require.Zero(t, read+pushed, "daprd 0 took no result before daprd 2 died")
	o.workflow.DaprN(2).Kill(t)

	m.WaitAllCompleted(t, ctx, 20*time.Second)
	assert.Equal(t, int32(instances), m.Ran(), "no activity may run again")
	read, pushed = o.workflow.RowReads(t, ctx)
	assert.Positive(t, read, "taken from the rows daprd 2 wrote")
	assert.Zero(t, pushed)
}
