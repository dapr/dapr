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
	suite.Register(new(resultviadeputy))
}

// resultviadeputy tests that an app allowed to run one activity on "deputy"
// cannot name another app's workflow, or deputy's own, as the destination of
// that activity's result.
type resultviadeputy struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	victim *daprd.Daprd
	deputy *daprd.Daprd
}

func (r *resultviadeputy) Setup(t *testing.T) []framework.Option {
	const victimPolicy = `
apiVersion: dapr.io/v1alpha1
kind: WorkflowAccessPolicy
metadata:
  name: victim-policy
scopes:
- victim
spec:
  rules:
  - callers:
    - appID: frontend
    workflows:
    - name: "*"
      operations: [schedule, get]
`
	const deputyPolicy = `
apiVersion: dapr.io/v1alpha1
kind: WorkflowAccessPolicy
metadata:
  name: deputy-policy
scopes:
- deputy
spec:
  rules:
  - callers:
    - appID: victim
    activities:
    - name: Charge
  - callers:
    - appID: attacker
    activities:
    - name: Echo
`

	r.sentry = sentry.New(t)
	r.place = placement.New(t, placement.WithSentry(t, r.sentry))
	r.sched = scheduler.New(t, scheduler.WithSentry(r.sentry), scheduler.WithID("dapr-scheduler-server-0"))
	newDaprd := func(appID, policy string) *daprd.Daprd {
		return daprd.New(t,
			daprd.WithAppID(appID),
			daprd.WithNamespace("default"),
			daprd.WithResourceFiles(policy),
			daprd.WithInMemoryActorStateStore("statestore"),
			daprd.WithPlacementAddresses(r.place.Address()),
			daprd.WithSchedulerAddresses(r.sched.Address()),
			daprd.WithSentry(t, r.sentry),
		)
	}
	r.victim = newDaprd("victim", victimPolicy)
	r.deputy = newDaprd("deputy", deputyPolicy)

	return []framework.Option{
		framework.WithProcesses(r.sentry, r.place, r.sched, r.victim, r.deputy),
	}
}

func (r *resultviadeputy) Run(t *testing.T, ctx context.Context) {
	r.place.WaitUntilRunning(t, ctx)
	r.sched.WaitUntilRunning(t, ctx)
	r.victim.WaitUntilRunning(t, ctx)
	r.deputy.WaitUntilRunning(t, ctx)

	victimApp := task.NewTaskRegistry()
	require.NoError(t, victimApp.AddWorkflowN("Order", func(c *task.WorkflowContext) (any, error) {
		var charged string
		err := c.CallActivity("Charge", task.WithActivityAppID("deputy")).Await(&charged)
		return charged, err
	}))
	victimClient := client.NewTaskHubGrpcClient(r.victim.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, victimClient.StartWorkItemListener(ctx, victimApp))

	var chargesRunning atomic.Int32
	deputyApp := task.NewTaskRegistry()
	require.NoError(t, deputyApp.AddWorkflowN("Refund", func(c *task.WorkflowContext) (any, error) {
		var charged string
		err := c.CallActivity("Charge").Await(&charged)
		return charged, err
	}))
	require.NoError(t, deputyApp.AddActivityN("Charge", func(task.ActivityContext) (any, error) {
		chargesRunning.Add(1)
		<-ctx.Done()
		return "charged", nil
	}))
	require.NoError(t, deputyApp.AddActivityN("Echo", func(c task.ActivityContext) (any, error) {
		var in string
		err := c.GetInput(&in)
		return in, err
	}))
	deputyClient := client.NewTaskHubGrpcClient(r.deputy.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, deputyClient.StartWorkItemListener(ctx, deputyApp))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NotEmpty(c, r.victim.GetMetadata(t, ctx).ActorRuntime.ActiveActors)
		assert.NotEmpty(c, r.deputy.GetMetadata(t, ctx).ActorRuntime.ActiveActors)
	}, 20*time.Second, 10*time.Millisecond)

	_, err := victimClient.ScheduleNewWorkflow(ctx, "Order", api.WithInstanceID("order-1"))
	require.NoError(t, err)
	_, err = deputyClient.ScheduleNewWorkflow(ctx, "Refund", api.WithInstanceID("refund-1"))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return chargesRunning.Load() == 2 }, 20*time.Second, 10*time.Millisecond)

	attacker := r.deputy.InternalGRPCClient(t, ctx, r.sentry, "attacker", "default")
	for workflowApp, instance := range map[string]string{"victim": "order-1", "deputy": "refund-1"} {
		taskScheduled, merr := proto.Marshal(&protos.HistoryEvent{
			EventId: 0,
			EventType: &protos.HistoryEvent_TaskScheduled{TaskScheduled: &protos.TaskScheduledEvent{
				Name:  "Echo",
				Input: wrapperspb.String(`"FORGED"`),
			}},
			Router: &protos.TaskRouter{SourceAppID: workflowApp},
		})
		require.NoError(t, merr)
		_, err = attacker.CallActor(ctx, internalv1pb.NewInternalInvokeRequest("Execute").
			WithActor("dapr.internal.default.deputy.activity", instance+"::0::1").
			WithData(taskScheduled))
		require.Error(t, err)
		assert.Equal(t, codes.PermissionDenied, status.Code(err), "result for %s/%s", workflowApp, instance)
	}

	order, err := victimClient.FetchWorkflowMetadata(ctx, "order-1")
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_RUNNING, order.GetRuntimeStatus())
	refund, err := deputyClient.FetchWorkflowMetadata(ctx, "refund-1")
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_RUNNING, refund.GetRuntimeStatus())
}
