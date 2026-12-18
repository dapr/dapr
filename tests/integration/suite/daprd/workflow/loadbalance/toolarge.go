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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(toolarge))
}

// toolarge has activities return a result larger than any report row may
// hold. For the keys that moved, the result is kept as its failure, of type
// ResultTooLarge, as a worker reports a result too large to send: the
// workflow sees the task fail rather than run it again and again. The keys
// that stayed get their result as before.
type toolarge struct {
	workflow *workflow.Workflow
}

func (l *toolarge) Setup(t *testing.T) []framework.Option {
	l.workflow = workflow.NewClustered(t, 2)
	return []framework.Option{framework.WithProcesses(l.workflow)}
}

func (l *toolarge) Run(t *testing.T, ctx context.Context) {
	l.workflow.WaitUntilRunning(t, ctx)

	const instances = 12
	output := strings.Repeat("x", 500*1024)
	route := &workflow.RouteComplete{Other: l.workflow.DaprN(1).GRPCConn(t, ctx)}
	m := l.workflow.StartMovedActivitiesOutput(t, ctx, route, instances, output)
	l.workflow.MoveKeys(t, ctx, 1)
	m.Release()

	statuses := make(map[string]protos.OrchestrationStatus, instances)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range m.IDs() {
			meta, err := m.Client().FetchWorkflowMetadata(ctx, id)
			if !assert.NoError(c, err) {
				return
			}
			st := meta.GetRuntimeStatus()
			assert.Contains(c, []protos.OrchestrationStatus{
				protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED,
				protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED,
			}, st, id)
			statuses[string(id)] = st
		}
	}, 20*time.Second, 200*time.Millisecond)

	var failed int
	for id, st := range statuses {
		if st == protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED {
			continue
		}
		failed++
		var errorType string
		for _, e := range fworkflow.ReadHistoryEvents(t, ctx, l.workflow.DB(), id) {
			if f := e.GetTaskFailed(); f != nil {
				errorType = f.GetFailureDetails().GetErrorType()
			}
		}
		assert.Equal(t, report.ResultTooLargeErrorType, errorType, id)
	}
	assert.Positive(t, failed, "no key moved")
	assert.Equal(t, int32(instances), m.Ran(), "no activity may run again")
}
