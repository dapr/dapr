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
	suite.Register(new(completion))
}

// completion tests that, with no WorkflowAccessPolicy loaded, another
// app cannot end a workflow by sending an ExecutionCompleted event through
// AddWorkflowEvent: only the workflow's own turn writes that event.
type completion struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	victim *daprd.Daprd
}

func (f *completion) Setup(t *testing.T) []framework.Option {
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

func (f *completion) Run(t *testing.T, ctx context.Context) {
	f.place.WaitUntilRunning(t, ctx)
	f.sched.WaitUntilRunning(t, ctx)
	f.victim.WaitUntilRunning(t, ctx)

	chargeStarted := make(chan struct{}, 1)
	releaseCharge := make(chan struct{})
	reg := task.NewTaskRegistry()
	require.NoError(t, reg.AddWorkflowN("Payment", func(c *task.WorkflowContext) (any, error) {
		var result string
		if err := c.CallActivity("Charge").Await(&result); err != nil {
			return nil, err
		}
		return result, nil
	}))
	require.NoError(t, reg.AddActivityN("Charge", func(task.ActivityContext) (any, error) {
		select {
		case chargeStarted <- struct{}{}:
		default:
		}
		<-releaseCharge
		return "LEGIT", nil
	}))
	cl := client.NewTaskHubGrpcClient(f.victim.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, reg))

	id, err := cl.ScheduleNewWorkflow(ctx, "Payment", api.WithInstanceID("payment-1"))
	require.NoError(t, err)
	select {
	case <-chargeStarted:
	case <-time.After(20 * time.Second):
		require.Fail(t, "activity Charge did not start")
	}

	forged, err := proto.Marshal(&protos.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionCompleted{
			ExecutionCompleted: &protos.ExecutionCompletedEvent{
				WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED,
				Result:         wrapperspb.String(`"FORGED"`),
			},
		},
	})
	require.NoError(t, err)

	attacker := f.victim.InternalGRPCClient(t, ctx, f.sentry, "attacker", "default")
	_, err = attacker.CallActor(ctx, internalv1pb.
		NewInternalInvokeRequest("AddWorkflowEvent").
		WithActor("dapr.internal.default.victim.workflow", string(id)).
		WithData(forged))
	require.Error(t, err)
	// InvalidArgument from the event type check, or PermissionDenied when the
	// caller check for apps without a policy refuses it first.
	assert.Contains(t, []codes.Code{codes.InvalidArgument, codes.PermissionDenied}, status.Code(err))

	meta, err := cl.FetchWorkflowMetadata(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_RUNNING, meta.GetRuntimeStatus())

	close(releaseCharge)
	meta, err = cl.WaitForWorkflowCompletion(ctx, id, api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, `"LEGIT"`, meta.GetOutput().GetValue())
}
