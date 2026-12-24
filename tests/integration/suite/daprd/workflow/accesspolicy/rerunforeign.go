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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(rerunforeign))
}

// rerunforeign tests that, with no WorkflowAccessPolicy loaded, another app
// cannot call RerunWorkflowInstance, the same-app second hop of a rerun that
// carries a complete workflow state.
type rerunforeign struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	victim *daprd.Daprd
}

func (f *rerunforeign) Setup(t *testing.T) []framework.Option {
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

func (f *rerunforeign) Run(t *testing.T, ctx context.Context) {
	f.place.WaitUntilRunning(t, ctx)
	f.sched.WaitUntilRunning(t, ctx)
	f.victim.WaitUntilRunning(t, ctx)

	// The workflow actor type is hosted once a worker connects.
	cl := client.NewTaskHubGrpcClient(f.victim.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, task.NewTaskRegistry()))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NotEmpty(c, f.victim.GetMetadata(t, ctx).ActorRuntime.ActiveActors)
	}, 20*time.Second, 10*time.Millisecond)

	attacker := f.victim.InternalGRPCClient(t, ctx, f.sentry, "attacker", "default")
	_, err := attacker.CallActor(ctx, internalv1pb.
		NewInternalInvokeRequest("RerunWorkflowInstance").
		WithActor("dapr.internal.default.victim.workflow", "forged-1"))
	require.Error(t, err)
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
}
