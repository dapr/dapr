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
	suite.Register(new(rowfull))
}

// rowfull reports a result too large to share a report row with another, for
// an activity no daprd waits for, so it is written as the row of its key.
// Then a stale report of the same key comes, to each daprd: it does not fit
// beside the first. It is answered OK, so a worker drops nothing, and the row
// keeps the large result, for the dispatch it is for: no stored report is
// dropped to make room. The row records the refusal instead, which fails the
// wait of any dispatch of the key waiting since, so that it runs again.
type rowfull struct {
	workflow *workflow.Workflow
}

func (r *rowfull) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.NewClustered(t, 2)
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *rowfull) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)
	r.workflow.BackendClientN(t, ctx, 0)
	r.workflow.BackendClientN(t, ctx, 1)

	const instanceID = "rowfull"
	genuine := wrapperspb.String(`"` + strings.Repeat("x", 300*1024) + `"`)
	complete := func(index int, result *wrapperspb.StringValue) error {
		_, err := protos.NewTaskHubSidecarServiceClient(r.workflow.DaprN(index).GRPCConn(t, ctx)).
			CompleteActivityTask(ctx, &protos.ActivityResponse{InstanceId: instanceID, TaskId: 0, Result: result})
		return err
	}
	genuineRow := func() *report.Row {
		t.Helper()
		row := r.workflow.ReadReportRow(t, ctx, instanceID)
		require.NotNil(t, row)
		require.Len(t, row.Reports, 1)
		var resp protos.ActivityResponse
		require.NoError(t, proto.Unmarshal(row.Reports[0].Response, &resp))
		assert.Equal(t, genuine.GetValue(), resp.GetResult().GetValue())
		return row
	}

	require.NoError(t, complete(0, genuine))
	assert.Empty(t, genuineRow().Refusals)

	// Each daprd, so that one of them forwards it to the key's owner.
	stale := wrapperspb.String(`"` + strings.Repeat("s", 100*1024) + `"`)
	for i := range 2 {
		require.NoError(t, complete(i, stale), "daprd %d", i)
	}
	assert.NotEmpty(t, genuineRow().Refusals, "the refusal is recorded")
}
