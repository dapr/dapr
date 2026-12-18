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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/client"
)

func init() {
	suite.Register(new(slotreleased))
}

// slotreleased caps daprd 0 at 8 activities. Eight activities run there, and
// their keys move while their results go to daprd 1. Once those results are
// taken from report rows, daprd 0 must free all 8 slots: the worker on daprd 1
// then leaves, and eight more activities, all on daprd 0 now, must run.
type slotreleased struct {
	workflow *workflow.Workflow
}

const slotCap = 8

func (s *slotreleased) Setup(t *testing.T) []framework.Option {
	appID := uuid.NewString()
	s.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID), daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: slotcap
spec:
  workflow:
    maxConcurrentActivityInvocations: 8
`)),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID)),
	)
	return []framework.Option{framework.WithProcesses(s.workflow)}
}

func (s *slotreleased) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)

	route := &workflow.RouteComplete{Other: s.workflow.DaprN(1).GRPCConn(t, ctx)}
	m := s.workflow.StartMovedActivities(t, ctx, route, slotCap)

	wctx, leave := context.WithCancel(ctx)
	defer leave()
	worker := client.NewTaskHubGrpcClient(s.workflow.DaprN(1).GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, worker.StartWorkItemListener(wctx, s.workflow.RegistryN(1)))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, s.workflow.HostsActorType(c, ctx, 1, s.workflow.ExecutorActorType(1)))
	}, 20*time.Second, 50*time.Millisecond)

	m.Release()
	m.WaitAllCompleted(t, ctx, 15*time.Second)

	leave()
	s.workflow.WaitForExactlyConnectedWorkersN(t, ctx, 1, 0)

	// The activities of the first round are released already, so these
	// return at once; each needs a free slot on daprd 0.
	before := m.Ran()
	for range slotCap {
		_, err := m.Client().ScheduleNewWorkflow(ctx, "moved")
		require.NoError(t, err)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, before+slotCap, m.Ran())
	}, 10*time.Second, 50*time.Millisecond)
}
