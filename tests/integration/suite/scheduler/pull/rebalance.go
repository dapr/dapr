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
	"sync"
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
// delivered once: a scheduler leaves, and the others restart their cron
// engines, which fire every job again, some of them on another scheduler.
type rebalance struct {
	cluster *cluster.Cluster
}

func (r *rebalance) Setup(t *testing.T) []framework.Option {
	// On Windows the framework kills a scheduler outright, so it cannot
	// leave the cluster gracefully.
	os.SkipWindows(t)

	r.cluster = cluster.New(t, cluster.WithCount(3))
	return []framework.Option{
		framework.WithProcesses(r.cluster),
	}
}

func (r *rebalance) Run(t *testing.T, ctx context.Context) {
	r.cluster.WaitUntilRunning(t, ctx)

	// The sidecar connects to every scheduler, as a sidecar does, with one
	// slot on each.
	scheds := make([]*scheduler.Scheduler, 3)
	streams := make([]*scheduler.Stream, 3)
	for i := range scheds {
		scheds[i] = r.cluster.SchedulerN(t, i)
		streams[i] = scheds[i].WatchJobsStream(t, ctx, sidecar("addr-1", free(1)))
	}
	scheduleJobs(t, ctx, scheds[0], 30)

	seen := make(map[string]int)
	ack := func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
		seen[resp.GetName()]++
		s.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	}

	// Each scheduler sends one of the jobs it owns to its slot, which the
	// sidecar answers, and parks the rest.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		scheduler.Drain(ack, streams...)
		var total pullState
		for _, sched := range scheds {
			total = total.add(pullStateOf(c, ctx, sched))
		}
		assert.Len(c, seen, 3, "each scheduler sends one job")
		assert.Equal(c, pullState{fired: 27, parked: 27, undelivered: total.undelivered}, total)
	}, time.Second*10, time.Millisecond*10)

	before := []pullState{pullStateOf(t, ctx, scheds[0]), pullStateOf(t, ctx, scheds[1])}

	// Scheduler 2 leaves. The others restart their cron engines, which own
	// its jobs from now on.
	scheds[2].Cleanup(t)
	scheds[0].WaitUntilHosts(t, ctx, 2)
	scheds[1].WaitUntilHosts(t, ctx, 2)
	waitUntilRestarted(t, ctx, scheds[:2], before, 27, [2]int{})

	for _, stream := range streams[:2] {
		stream.PullSlots(actorType, 100)
	}
	waitUntilDone(t, ctx, scheds[:2], func() int {
		scheduler.Drain(ack, streams[:2]...)
		return len(seen)
	})

	for name, n := range seen {
		assert.Equal(t, 1, n, "%s was delivered more than once", name)
	}
}

// scheduleJobs schedules n pull jobs due now, one actor each.
func scheduleJobs(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, n int) {
	t.Helper()

	client := sched.Client(t, ctx)
	var wg sync.WaitGroup
	for i := range n {
		id := strconv.Itoa(i)
		wg.Go(func() {
			_, err := client.ScheduleJob(ctx, sched.JobNowPull("job-"+id, namespace, appID, actorType, "instance"+id+"::0"))
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	require.False(t, t.Failed())
}

// pullState is what one scheduler holds of the test app's pull triggers.
type pullState struct {
	// fired and staged are the running cron engine's triggers that are not
	// answered, and those it staged as undeliverable.
	fired, staged float64
	// parked and sent are the triggers the pull dispatcher waits to send, and
	// those it sent that the sidecar has not answered, of every engine.
	parked, sent float64
	// undelivered counts every trigger answered undeliverable.
	undelivered float64
}

func pullStateOf(t assert.TestingT, ctx context.Context, sched *scheduler.Scheduler) pullState {
	fired, staged := sched.ScalingGauges(t, ctx, namespace, appID)
	m := sched.Metrics(t, ctx)
	return pullState{
		fired:       fired,
		staged:      staged,
		parked:      m.SumWithLabels("dapr_scheduler_workflow_activity_backlog", "app_id:"+appID),
		sent:        m.SumWithLabels("dapr_scheduler_workflow_activity_inflight", "app_id:"+appID),
		undelivered: m.SumWithLabels("dapr_scheduler_jobs_undelivered_total", "type:actor"),
	}
}

func (p pullState) add(o pullState) pullState {
	return pullState{
		fired:       p.fired + o.fired,
		staged:      p.staged + o.staged,
		parked:      p.parked + o.parked,
		sent:        p.sent + o.sent,
		undelivered: p.undelivered + o.undelivered,
	}
}

// waitUntilRestarted waits until each of scheds has handled its cron engine
// restart: it handed back undeliverable every trigger it had parked before,
// and parks every trigger its new engine fires. sent holds each scheduler's
// triggers sent before the restart and not answered. The new engines fire
// the jobs left between them.
func waitUntilRestarted(t *testing.T, ctx context.Context, scheds []*scheduler.Scheduler, before []pullState, left int, sent [2]int) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var fired float64
		for i, sched := range scheds {
			st := pullStateOf(c, ctx, sched)
			fired += st.fired
			assert.GreaterOrEqual(c, st.undelivered-before[i].undelivered, before[i].parked,
				"scheduler %d hands back the triggers it parked before the restart", i)
			assert.Equal(c, pullState{
				fired: st.fired, parked: st.fired, sent: float64(sent[i]), undelivered: st.undelivered,
			}, st, "scheduler %d parks every trigger of its new engine", i)
		}
		assert.InDelta(c, left, fired, 0, "the new engines fire every job left")
	}, time.Second*10, time.Millisecond*10)
}

// waitUntilDone waits until every job is delivered, as drain reports, then
// until scheds hold no trigger, so none can be delivered later. drain answers
// each delivery as it comes, so it runs without reading the metrics.
func waitUntilDone(t *testing.T, ctx context.Context, scheds []*scheduler.Scheduler, drain func() int) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 30, drain(), "every job is delivered")
	}, time.Second*10, time.Millisecond*10)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		drain()
		for i, sched := range scheds {
			st := pullStateOf(c, ctx, sched)
			assert.Equal(c, pullState{undelivered: st.undelivered}, st, "scheduler %d holds no trigger", i)
		}
	}, time.Second*10, time.Millisecond*10)
}
