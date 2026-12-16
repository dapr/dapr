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
	suite.Register(new(rebalance))
}

// rebalance checks pull triggers parked across a scheduler rebalance are each
// delivered once, though every restarted cron engine fires them again and
// some move to another scheduler.
type rebalance struct {
	cluster *cluster.Cluster
}

func (r *rebalance) Setup(t *testing.T) []framework.Option {
	os.SkipWindows(t)

	r.cluster = cluster.New(t, cluster.WithCount(3))
	return []framework.Option{
		framework.WithProcesses(r.cluster),
	}
}

func (r *rebalance) Run(t *testing.T, ctx context.Context) {
	r.cluster.WaitUntilRunning(t, ctx)

	// The sidecar connects to every scheduler, as a sidecar does. Each
	// scheduler sends one of the jobs it owns to the one slot and parks the
	// rest.
	scheds := make([]*scheduler.Scheduler, 3)
	streams := make([]*scheduler.Stream, 3)
	for i := range scheds {
		scheds[i] = r.cluster.SchedulerN(t, i)
		streams[i] = scheds[i].WatchJobsStream(t, ctx, sidecar("addr-1", free(1)))
		scheds[i].WaitUntilStreamsConnected(t, ctx, 1)
	}

	client := scheds[0].Client(t, ctx)
	for i := range 30 {
		id := strconv.Itoa(i)
		_, err := client.ScheduleJob(ctx, scheds[0].JobNowPull("job-"+id, namespace, appID, actorType, "instance"+id+"::0"))
		require.NoError(t, err)
	}

	seen := make(map[string]int)
	ack := func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
		seen[resp.GetName()]++
		s.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	}
	scheduler.RecvAll(time.Second*2, ack, streams...)
	require.NotEmpty(t, seen)
	require.LessOrEqual(t, len(seen), 3, "one slot on each scheduler")

	scheds[2].RestartGraceful(t, ctx)
	r.cluster.WaitUntilRunning(t, ctx)
	streams[2] = scheds[2].WatchJobsStream(t, ctx, sidecar("addr-1", free(0)))
	scheds[2].WaitUntilStreamsConnected(t, ctx, 1)
	for _, sched := range scheds {
		sched.WaitUntilLeadership(t, ctx, 3)
	}

	// Every scheduler has sent the new host list, which it does only after
	// telling its pool the cron engine restarted. Each restart on the
	// schedulers that kept running hands their parked triggers back
	// undeliverable, so wait until that count stops moving.
	var last float64
	since := time.Now()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		var n float64
		for _, sched := range scheds[:2] {
			n += sched.Metrics(c, ctx).SumWithLabels("dapr_scheduler_jobs_undelivered_total", "type:actor")
		}
		if n != last {
			last, since = n, time.Now()
		}
		assert.GreaterOrEqual(c, time.Since(since), time.Second*2)
	}, time.Second*20, time.Millisecond*100)

	for _, stream := range streams {
		stream.PullSlots(actorType, 100)
	}
	scheduler.RecvAll(time.Second*3, ack, streams...)

	assert.Len(t, seen, 30, "every job is delivered")
	for name, n := range seen {
		assert.Equal(t, 1, n, "%s was delivered more than once", name)
	}
}
