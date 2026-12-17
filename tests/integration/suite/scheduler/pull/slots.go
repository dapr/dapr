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

package pull

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1 "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(slots))
}

// slots asserts the scheduler delivers pull triggers only against the slots
// the sidecar grants: it tells the sidecar what waits, delivers nothing
// before a grant and no more than granted, a result returns no slot, grants
// for an actor type the stream does not host are ignored, a granted delivery
// counts off the demand on both sides so no new demand says the same, and a
// grant beyond what waits comes back with the next demand.
type slots struct {
	scheduler *scheduler.Scheduler
}

func (s *slots) Setup(t *testing.T) []framework.Option {
	s.scheduler = scheduler.New(t)
	return []framework.Option{
		framework.WithProcesses(s.scheduler),
	}
}

func (s *slots) Run(t *testing.T, ctx context.Context) {
	s.scheduler.WaitUntilRunning(t, ctx)

	const unhosted = "dapr.internal.default.myapp.unhosted"

	client := s.scheduler.Client(t, ctx)
	initial := sidecar("127.0.0.1:1000")
	initial.PullActorTypes = append(initial.PullActorTypes, unhosted)
	stream := s.scheduler.WatchJobsStream(t, ctx, initial)
	s.scheduler.WaitUntilSidecarsConnected(t, ctx, 1)

	want := []string{"pull-1", "pull-2", "pull-3"}
	for _, name := range want {
		_, err := client.ScheduleJob(ctx, s.scheduler.JobNowPull(name, namespace, appID, actorType, name+"::0"))
		require.NoError(t, err)
	}
	_, err := client.ScheduleJob(ctx, s.scheduler.JobNowPull("unhosted-1", namespace, appID, unhosted, "unhosted-1::0"))
	require.NoError(t, err)

	demand := stream.WaitDemand(func(d *schedulerv1.PullDemand) bool { return d.GetWaiting() == 3 })
	assert.Equal(t, actorType, demand.GetActorType())
	assert.Equal(t, schedulerv1.PriorityLevel_PRIORITY_LEVEL_NORMAL, demand.GetLevel())
	assert.Equal(t, uint32(0), demand.GetReturned())
	// Triggers and demands come in order: what the scheduler delivered before
	// a demand is received before it.
	stream.NothingDelivered()

	// A grant of an actor type the stream does not host delivers nothing: it
	// would come before the deliveries of the grant after it.
	stream.Grant(unhosted, 5)
	stream.Grant(actorType, 2)
	first, second := stream.Recv(), stream.Recv()
	assert.True(t, first.GetGranted())
	assert.True(t, second.GetGranted())
	assert.Subset(t, want, []string{first.GetName(), second.GetName()})

	// One trigger still waits, as the sidecar counts from the demand of 3 and
	// the two granted deliveries, so no demand follows them. A result returns
	// no slot: had it, or had a third gone out on the two grants, the grant
	// after it would all come back.
	stream.Result(first.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	stream.Grant(actorType, 3)
	third := stream.Recv()
	assert.True(t, third.GetGranted())
	assert.ElementsMatch(t, want, []string{first.GetName(), second.GetName(), third.GetName()})
	demand = stream.WaitDemand(func(d *schedulerv1.PullDemand) bool { return d.GetActorType() == actorType })
	assert.Equal(t, uint32(0), demand.GetWaiting(), "the first demand after the demand of 3 comes once nothing waits")
	assert.Equal(t, uint32(2), demand.GetReturned(), "the slots granted beyond what waited come back")
	stream.NothingDelivered()
}
