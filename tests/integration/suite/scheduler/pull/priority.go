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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1 "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(priority))
}

// priority asserts parked pull triggers are delivered by level, highest
// first, that no level means normal, and that the demand sent to the sidecar
// names the highest level still waiting.
type priority struct {
	scheduler *scheduler.Scheduler
}

func (p *priority) Setup(t *testing.T) []framework.Option {
	p.scheduler = scheduler.New(t)
	return []framework.Option{
		framework.WithProcesses(p.scheduler),
	}
}

func (p *priority) Run(t *testing.T, ctx context.Context) {
	p.scheduler.WaitUntilRunning(t, ctx)
	client := p.scheduler.Client(t, ctx)

	stream := p.scheduler.WatchJobsStream(t, ctx, sidecar("127.0.0.1:1000"))
	p.scheduler.WaitUntilSidecarsConnected(t, ctx, 1)

	schedule := func(name string, level schedulerv1.PriorityLevel) {
		req := p.scheduler.JobNowPull(name, namespace, appID, actorType, name+"::0")
		req.Metadata.ConcurrencyKey = new("act")
		if level != schedulerv1.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED {
			req.Metadata.Priority = &schedulerv1.JobPriority{Level: level.Enum()}
		}
		_, err := client.ScheduleJob(ctx, req)
		require.NoError(t, err)
	}
	schedule("background", schedulerv1.PriorityLevel_PRIORITY_LEVEL_BACKGROUND)
	schedule("low", schedulerv1.PriorityLevel_PRIORITY_LEVEL_LOW)
	schedule("unset", schedulerv1.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED)
	schedule("high", schedulerv1.PriorityLevel_PRIORITY_LEVEL_HIGH)
	schedule("critical", schedulerv1.PriorityLevel_PRIORITY_LEVEL_CRITICAL)

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, 5.0, p.scheduler.Metrics(t, ctx).SumWithLabels("dapr_scheduler_pull_backlog", "actor_type:"+actorType), 0)
	}, time.Second*20, time.Millisecond*10)

	for i, want := range []struct {
		name  string
		level schedulerv1.PriorityLevel
	}{
		{"critical", schedulerv1.PriorityLevel_PRIORITY_LEVEL_CRITICAL},
		{"high", schedulerv1.PriorityLevel_PRIORITY_LEVEL_HIGH},
		{"unset", schedulerv1.PriorityLevel_PRIORITY_LEVEL_NORMAL},
		{"low", schedulerv1.PriorityLevel_PRIORITY_LEVEL_LOW},
		{"background", schedulerv1.PriorityLevel_PRIORITY_LEVEL_BACKGROUND},
	} {
		//nolint:gosec // at most 5
		waiting := uint32(5 - i)
		demand := stream.WaitDemand(func(d *schedulerv1.PullDemand) bool { return d.GetWaiting() == waiting })
		assert.Equal(t, want.level, demand.GetLevel())
		assert.Equal(t, actorType, demand.GetActorType())

		stream.Grant(actorType, 1)
		resp := stream.Recv()
		require.Equal(t, want.name, resp.GetName())
		assert.True(t, resp.GetPull())
		assert.True(t, resp.GetGranted())
		stream.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	}
	// Each grant was used: the last delivery left nothing waiting, which the
	// sidecar counts itself, so the next demand is the one returning a slot
	// granted with nothing waiting, and it returns only that slot.
	stream.Grant(actorType, 1)
	demand := stream.WaitDemand(func(*schedulerv1.PullDemand) bool { return true })
	assert.Equal(t, uint32(0), demand.GetWaiting())
	assert.Equal(t, uint32(1), demand.GetReturned())
	stream.NothingDelivered()
}
