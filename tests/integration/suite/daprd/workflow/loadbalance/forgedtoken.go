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
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(forgedtoken))
}

// forgedtoken sends forged reports to daprd 1 while activities whose keys
// moved run on daprd 0: one with another dispatch's completion token, one for
// a task the workflow never scheduled, and one for an instance that does not
// exist. Some become report rows. None completes a task: only the daprd that
// dispatched an activity builds its result event, from its own dispatch,
// after the engine checked the token, as without report rows. The genuine
// results then complete every workflow.
type forgedtoken struct {
	workflow *workflow.Workflow
}

func (f *forgedtoken) Setup(t *testing.T) []framework.Option {
	f.workflow = workflow.NewClustered(t, 2)
	return []framework.Option{framework.WithProcesses(f.workflow)}
}

func (f *forgedtoken) Run(t *testing.T, ctx context.Context) {
	f.workflow.WaitUntilRunning(t, ctx)

	const instances = 32
	route := &workflow.RouteComplete{Other: f.workflow.DaprN(1).GRPCConn(t, ctx)}
	m := f.workflow.StartMovedActivities(t, ctx, route, instances)
	f.workflow.MoveKeys(t, ctx, 1)

	sidecar := protos.NewTaskHubSidecarServiceClient(f.workflow.DaprN(1).GRPCConn(t, ctx))
	for _, id := range m.IDs() {
		for _, forged := range []*protos.ActivityResponse{
			{InstanceId: string(id), TaskId: 0, Result: wrapperspb.String(`"forged"`), CompletionToken: "forged"},
			{InstanceId: string(id), TaskId: 5, Result: wrapperspb.String(`"forged"`)},
			{InstanceId: string(id) + "-other", TaskId: 0, Result: wrapperspb.String(`"forged"`)},
		} {
			_, err := sidecar.CompleteActivityTask(ctx, forged)
			require.NoError(t, err)
		}
	}

	// Long enough for the dispatching daprd to read every row more than
	// once.
	time.Sleep(4 * time.Second)
	for _, id := range m.IDs() {
		meta, err := m.Client().FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_RUNNING, meta.GetRuntimeStatus(), id)
		_, err = m.Client().FetchWorkflowMetadata(ctx, api.InstanceID(string(id)+"-other"))
		require.Error(t, err)
	}

	m.Release()
	m.WaitAllCompleted(t, ctx, 15*time.Second)
	assert.Equal(t, int32(instances), m.Ran(), "no activity may run again")
}
