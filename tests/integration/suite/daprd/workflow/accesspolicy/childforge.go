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

package accesspolicy

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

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
	suite.Register(new(childforge))
}

// childforge tests that an app allowed to schedule one workflow cannot
// create it under the ID of another workflow's future child and name that
// workflow as its parent, which would deliver its output as the child's
// result.
type childforge struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	victim *daprd.Daprd
}

func (c *childforge) Setup(t *testing.T) []framework.Option {
	const policy = `
apiVersion: dapr.io/v1alpha1
kind: WorkflowAccessPolicy
metadata:
  name: victim-policy
scopes:
- victim
spec:
  rules:
  - callers:
    - appID: attacker
    workflows:
    - name: Echo
      operations: [schedule]
`
	c.sentry = sentry.New(t)
	c.place = placement.New(t, placement.WithSentry(t, c.sentry))
	c.sched = scheduler.New(t, scheduler.WithSentry(c.sentry), scheduler.WithID("dapr-scheduler-server-0"))
	c.victim = daprd.New(t,
		daprd.WithAppID("victim"),
		daprd.WithNamespace("default"),
		daprd.WithInMemoryActorStateStore("statestore"),
		daprd.WithResourceFiles(policy),
		daprd.WithPlacementAddresses(c.place.Address()),
		daprd.WithSchedulerAddresses(c.sched.Address()),
		daprd.WithSentry(t, c.sentry),
	)

	return []framework.Option{
		framework.WithProcesses(c.sentry, c.place, c.sched, c.victim),
	}
}

func (c *childforge) Run(t *testing.T, ctx context.Context) {
	c.place.WaitUntilRunning(t, ctx)
	c.sched.WaitUntilRunning(t, ctx)
	c.victim.WaitUntilRunning(t, ctx)

	var approvalRuns atomic.Int32
	reg := task.NewTaskRegistry()
	require.NoError(t, reg.AddWorkflowN("Order", func(wc *task.WorkflowContext) (any, error) {
		var decision string
		if err := wc.CallChildWorkflow("Approval").Await(&decision); err != nil {
			return nil, err
		}
		return decision, nil
	}))
	require.NoError(t, reg.AddWorkflowN("Approval", func(*task.WorkflowContext) (any, error) {
		approvalRuns.Add(1)
		return "approved-by-victim", nil
	}))
	require.NoError(t, reg.AddWorkflowN("Echo", func(wc *task.WorkflowContext) (any, error) {
		var in string
		if err := wc.GetInput(&in); err != nil {
			return nil, err
		}
		return in, nil
	}))
	cl := client.NewTaskHubGrpcClient(c.victim.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, reg))
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		assert.NotEmpty(col, c.victim.GetMetadata(t, ctx).ActorRuntime.ActiveActors)
	}, 20*time.Second, 10*time.Millisecond)

	// Echo under the ID Order gives its first child, naming Order as parent.
	create, err := proto.Marshal(&protos.CreateWorkflowInstanceRequest{StartEvent: &protos.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
			Name:             "Echo",
			Input:            wrapperspb.String(`"approved-by-attacker"`),
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "order-9:0000"},
			ParentInstance: &protos.ParentInstanceInfo{
				Name:             wrapperspb.String("Order"),
				WorkflowInstance: &protos.WorkflowInstance{InstanceId: "order-9"},
				TaskScheduledId:  0,
			},
		}},
	}})
	require.NoError(t, err)

	attacker := c.victim.InternalGRPCClient(t, ctx, c.sentry, "attacker", "default")
	_, err = attacker.CallActor(ctx, internalv1pb.NewInternalInvokeRequest("CreateWorkflowInstance").
		WithActor("dapr.internal.default.victim.workflow", "order-9:0000").
		WithData(create))
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	_, err = cl.ScheduleNewWorkflow(ctx, "Order", api.WithInstanceID("order-9"))
	require.NoError(t, err)
	order, err := cl.WaitForWorkflowCompletion(ctx, "order-9", api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, `"approved-by-victim"`, order.GetOutput().GetValue())
	assert.Equal(t, int32(1), approvalRuns.Load())
}
