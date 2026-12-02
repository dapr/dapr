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

package security

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(createnoinstance))
}

// createnoinstance tests that a CreateWorkflowInstance whose start event has
// no workflow instance is refused, and does not crash the daprd hosting the
// workflow.
type createnoinstance struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	victim *daprd.Daprd
}

func (c *createnoinstance) Setup(t *testing.T) []framework.Option {
	c.sentry = sentry.New(t)
	c.place = placement.New(t, placement.WithSentry(t, c.sentry))
	c.sched = scheduler.New(t, scheduler.WithSentry(c.sentry), scheduler.WithID("dapr-scheduler-server-0"))
	c.victim = daprd.New(t,
		daprd.WithAppID("victim"),
		daprd.WithNamespace("default"),
		daprd.WithInMemoryActorStateStore("statestore"),
		daprd.WithPlacementAddresses(c.place.Address()),
		daprd.WithSchedulerAddresses(c.sched.Address()),
		daprd.WithSentry(t, c.sentry),
	)

	return []framework.Option{
		framework.WithProcesses(c.sentry, c.place, c.sched, c.victim),
	}
}

func (c *createnoinstance) Run(t *testing.T, ctx context.Context) {
	c.place.WaitUntilRunning(t, ctx)
	c.sched.WaitUntilRunning(t, ctx)
	c.victim.WaitUntilRunning(t, ctx)

	reg := task.NewTaskRegistry()
	require.NoError(t, reg.AddOrchestratorN("Hello", func(*task.OrchestrationContext) (any, error) {
		return "hello", nil
	}))
	cl := client.NewTaskHubGrpcClient(c.victim.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, reg))

	// Wait for the workflow actor type to be hosted.
	id, err := cl.ScheduleNewOrchestration(ctx, "Hello", api.WithInstanceID("first"))
	require.NoError(t, err)
	_, err = cl.WaitForOrchestrationCompletion(ctx, id)
	require.NoError(t, err)

	createReq, err := proto.Marshal(&protos.CreateWorkflowInstanceRequest{
		StartEvent: &protos.HistoryEvent{
			EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{Name: "Hello"},
			},
		},
	})
	require.NoError(t, err)

	attacker := c.victim.InternalGRPCClient(t, ctx, c.sentry, "attacker", "default")
	_, err = attacker.CallActor(ctx, internalv1pb.
		NewInternalInvokeRequest("CreateWorkflowInstance").
		WithActor("dapr.internal.default.victim.workflow", "poison").
		WithData(createReq))
	require.ErrorContains(t, err, "missing workflow instance")

	id, err = cl.ScheduleNewOrchestration(ctx, "Hello", api.WithInstanceID("second"))
	require.NoError(t, err)
	meta, err := cl.WaitForOrchestrationCompletion(ctx, id, api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, `"hello"`, meta.GetOutput().GetValue())
}
