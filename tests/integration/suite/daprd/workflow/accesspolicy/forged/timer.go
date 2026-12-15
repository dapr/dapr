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

package forged

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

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
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(forgedtimer))
}

// forgedtimer tests that, with no WorkflowAccessPolicy loaded, another app
// cannot fire a workflow's timer early by forwarding a timer reminder to the
// workflow actor: only replicas of the workflow's app forward reminders.
type forgedtimer struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	victim *daprd.Daprd
}

func (f *forgedtimer) Setup(t *testing.T) []framework.Option {
	f.sentry = sentry.New(t)
	f.place = placement.New(t, placement.WithSentry(t, f.sentry))
	f.sched = scheduler.New(t, scheduler.WithSentry(f.sentry), scheduler.WithID("dapr-scheduler-server-0"))
	f.victim = daprd.New(t,
		daprd.WithAppID("victim"),
		daprd.WithNamespace("default"),
		daprd.WithInMemoryActorStateStore("statestore"),
		daprd.WithPlacementAddresses(f.place.Address()),
		daprd.WithSchedulerAddresses(f.sched.Address()),
		daprd.WithSentry(t, f.sentry),
	)

	return []framework.Option{
		framework.WithProcesses(f.sentry, f.place, f.sched, f.victim),
	}
}

func (f *forgedtimer) Run(t *testing.T, ctx context.Context) {
	f.place.WaitUntilRunning(t, ctx)
	f.sched.WaitUntilRunning(t, ctx)
	f.victim.WaitUntilRunning(t, ctx)

	reg := task.NewTaskRegistry()
	require.NoError(t, reg.AddWorkflowN("GracePeriod", func(c *task.WorkflowContext) (any, error) {
		if err := c.CreateTimer(24 * time.Hour).Await(nil); err != nil {
			return nil, err
		}
		return "GRACE_PERIOD_OVER", nil
	}))
	cl := client.NewTaskHubGrpcClient(f.victim.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, reg))

	id, err := cl.ScheduleNewWorkflow(ctx, "GracePeriod", api.WithInstanceID("grace-1"))
	require.NoError(t, err)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		history, herr := cl.GetInstanceHistory(ctx, id)
		if !assert.NoError(c, herr) {
			return
		}
		var created bool
		for _, event := range history.GetEvents() {
			created = created || event.GetTimerCreated() != nil
		}
		assert.True(c, created, "the workflow has not created its timer yet")
	}, 20*time.Second, 10*time.Millisecond)

	// The timer is the workflow's first action, so its ID is 0. Only a
	// generation lower than the instance's is ignored.
	timerFired, err := anypb.New(&backend.DurableTimer{
		Generation: math.MaxUint64,
		TimerEvent: &protos.HistoryEvent{
			EventId:   -1,
			EventType: &protos.HistoryEvent_TimerFired{TimerFired: &protos.TimerFiredEvent{TimerId: 0}},
		},
	})
	require.NoError(t, err)

	attacker := f.victim.InternalGRPCClient(t, ctx, f.sentry, "attacker", "default")
	_, err = attacker.CallActorReminder(ctx, &internalv1pb.Reminder{
		ActorType: "dapr.internal.default.victim.workflow",
		ActorId:   string(id),
		Name:      "timer-forged",
		Data:      timerFired,
	})
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))

	meta, err := cl.FetchWorkflowMetadata(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_RUNNING, meta.GetRuntimeStatus())
}
