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
	"strconv"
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
	os.SkipWindows(t)

	r.cluster = cluster.New(t, cluster.WithCount(3))
	return []framework.Option{
		framework.WithProcesses(r.cluster),
	}
}

func (r *rebalancerefused) Run(t *testing.T, ctx context.Context) {
	r.cluster.WaitUntilRunning(t, ctx)

	// The sidecar has one slot on schedulers 0 and 1, which each send it one
	// of the jobs they own and park the rest. Scheduler 2, the one restarted,
	// parks all of its jobs.
	scheds := make([]*scheduler.Scheduler, 3)
	streams := make([]*scheduler.Stream, 3)
	for i := range scheds {
		scheds[i] = r.cluster.SchedulerN(t, i)
		slots := free(1)
		if i == 2 {
			slots = free(0)
		}
		streams[i] = scheds[i].WatchJobsStream(t, ctx, sidecar("addr-1", slots))
		scheds[i].WaitUntilStreamsConnected(t, ctx, 1)
	}

	client := scheds[0].Client(t, ctx)
	for i := range 30 {
		id := strconv.Itoa(i)
		_, err := client.ScheduleJob(ctx, scheds[0].JobNowPull("job-"+id, namespace, appID, actorType, "instance"+id+"::0"))
		require.NoError(t, err)
	}

	type delivery struct {
		stream *scheduler.Stream
		id     uint64
	}
	seen := make(map[string]int)
	held := make(map[string]delivery)
	scheduler.RecvAll(time.Second*2, func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
		seen[resp.GetName()]++
		held[resp.GetName()] = delivery{stream: s, id: resp.GetId()}
	}, streams...)
	require.NotEmpty(t, held)
	require.LessOrEqual(t, len(held), 2, "one slot on each of schedulers 0 and 1")

	scheds[2].RestartGraceful(t, ctx)
	r.cluster.WaitUntilRunning(t, ctx)
	streams[2] = scheds[2].WatchJobsStream(t, ctx, sidecar("addr-1", free(0)))
	scheds[2].WaitUntilStreamsConnected(t, ctx, 1)
	for _, sched := range scheds {
		sched.WaitUntilLeadership(t, ctx, 3)
	}

	// Each engine restart on schedulers 0 and 1 hands their parked triggers
	// back undeliverable, so the count is positive on both once their pools
	// have handled a restart. Wait until it stops moving.
	var last [2]float64
	since := time.Now()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		for i, sched := range scheds[:2] {
			n := sched.Metrics(c, ctx).SumWithLabels("dapr_scheduler_jobs_undelivered_total", "type:actor")
			if n != last[i] {
				last[i], since = n, time.Now()
			}
			assert.Positive(c, n, "scheduler %d has handled a cron engine restart", i)
		}
		assert.GreaterOrEqual(c, time.Since(since), time.Second*2)
	}, time.Second*20, time.Millisecond*100)

	// The sidecar refuses the triggers it was sent before the restart.
	for _, d := range held {
		d.stream.Result(d.id, schedulerv1.WatchJobsRequestResultStatus_NO_CAPACITY)
	}

	for _, stream := range streams {
		stream.PullSlots(actorType, 100)
	}
	scheduler.RecvAll(time.Second*5, func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
		seen[resp.GetName()]++
		s.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	}, streams...)

	assert.Len(t, seen, 30, "every job is delivered")
	for name, n := range seen {
		if _, ok := held[name]; ok {
			assert.Equal(t, 2, n, "%s was refused once and must then be delivered once", name)
		} else {
			assert.Equal(t, 1, n, "%s must be delivered once", name)
		}
	}
}
