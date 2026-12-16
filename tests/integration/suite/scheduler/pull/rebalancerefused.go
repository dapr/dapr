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
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler/cluster"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(rebalancerefused))
}

// rebalancerefused checks a pull trigger dispatched before a scheduler
// rebalance, and refused by its sidecar after it, is run once: the restarted
// cron engine fires the job again, so the refused trigger is not parked
// again.
type rebalancerefused struct {
	cluster *cluster.Cluster
}

func (r *rebalancerefused) Setup(t *testing.T) []framework.Option {
	// On Windows the framework kills a scheduler outright, so it cannot
	// leave the cluster gracefully.
	os.SkipWindows(t)

	r.cluster = cluster.New(t, cluster.WithCount(3))
	return []framework.Option{
		framework.WithProcesses(r.cluster),
	}
}

func (r *rebalancerefused) Run(t *testing.T, ctx context.Context) {
	r.cluster.WaitUntilRunning(t, ctx)

	// The sidecar has one slot on schedulers 0 and 1, which each send it one
	// of the jobs they own and park the rest. Scheduler 2, the one that
	// leaves, parks all of its jobs.
	scheds := make([]*scheduler.Scheduler, 3)
	streams := make([]*scheduler.Stream, 3)
	for i := range scheds {
		scheds[i] = r.cluster.SchedulerN(t, i)
		slots := free(1)
		if i == 2 {
			slots = free(0)
		}
		streams[i] = scheds[i].WatchJobsStream(t, ctx, sidecar("addr-1", slots))
	}
	scheduleJobs(t, ctx, scheds[0], 30)

	type delivery struct {
		stream *scheduler.Stream
		id     uint64
	}
	seen := make(map[string]int)
	held := make(map[string]delivery)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		scheduler.Drain(func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
			seen[resp.GetName()]++
			held[resp.GetName()] = delivery{stream: s, id: resp.GetId()}
		}, streams...)
		var total pullState
		for _, sched := range scheds {
			total = total.add(pullStateOf(c, ctx, sched))
		}
		assert.Len(c, held, 2, "schedulers 0 and 1 each send one job")
		assert.Equal(c, pullState{fired: 30, parked: 28, sent: 2, undelivered: total.undelivered}, total)
	}, time.Second*10, time.Millisecond*10)

	before := []pullState{pullStateOf(t, ctx, scheds[0]), pullStateOf(t, ctx, scheds[1])}

	// Scheduler 2 leaves, and schedulers 0 and 1 restart their cron engines.
	// Each restart hands their parked triggers back undeliverable and marks
	// the one they sent as fired by the engine before it.
	scheds[2].Cleanup(t)
	scheds[0].WaitUntilHosts(t, ctx, 2)
	scheds[1].WaitUntilHosts(t, ctx, 2)
	waitUntilRestarted(t, ctx, scheds[:2], before, 30, [2]int{1, 1})

	// The sidecar refuses the triggers it was sent before the restart.
	for _, d := range held {
		d.stream.Result(d.id, schedulerv1.WatchJobsRequestResultStatus_NO_CAPACITY)
	}

	for _, stream := range streams[:2] {
		stream.PullSlots(actorType, 100)
	}
	waitUntilDone(t, ctx, scheds[:2], func() int {
		scheduler.Drain(func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
			seen[resp.GetName()]++
			s.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
		}, streams[:2]...)
		return len(seen)
	})

	for name, n := range seen {
		if _, ok := held[name]; ok {
			assert.Equal(t, 2, n, "%s was refused once and must then be delivered once", name)
		} else {
			assert.Equal(t, 1, n, "%s must be delivered once", name)
		}
	}
}
