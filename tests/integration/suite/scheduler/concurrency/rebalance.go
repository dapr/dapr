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

package concurrency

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

// rebalance checks triggers waiting on a concurrency gate across a scheduler
// rebalance are each delivered once: a scheduler leaves, and the others
// restart their cron engines, which fire every job again. Only a trigger in
// flight at the restart may be delivered a second time.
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

	initial := &schedulerv1.WatchJobsRequestInitial{
		AppId:          "myapp",
		Namespace:      "default",
		ActorTypes:     []string{"mytype"},
		AcceptJobTypes: []schedulerv1.JobTargetType{schedulerv1.JobTargetType_JOB_TARGET_TYPE_ACTOR_REMINDER},
		ConcurrencyLimits: []*schedulerv1.ConcurrencyLimit{{
			Target:        &schedulerv1.ConcurrencyLimit_Actor{Actor: &schedulerv1.ConcurrencyLimitActor{Type: "mytype"}},
			MaxConcurrent: 1,
		}},
	}

	scheds := make([]*scheduler.Scheduler, 3)
	streams := make([]*scheduler.Stream, 3)
	for i := range scheds {
		scheds[i] = r.cluster.SchedulerN(t, i)
		streams[i] = scheds[i].WatchJobsStream(t, ctx, initial)
	}

	client := scheds[0].Client(t, ctx)
	var wg sync.WaitGroup
	for i := range 30 {
		id := strconv.Itoa(i)
		wg.Go(func() {
			_, err := client.ScheduleJob(ctx, scheds[0].JobNowActor("job-"+id, "default", "myapp", "mytype", "actor-"+id))
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	require.False(t, t.Failed())

	// Each scheduler sends one job it owns, holding its gate of one, and
	// keeps the rest waiting on it.
	type delivery struct {
		stream *scheduler.Stream
		id     uint64
	}
	held := make(map[string]delivery)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		scheduler.Drain(func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
			held[resp.GetName()] = delivery{stream: s, id: resp.GetId()}
		}, streams...)
		var total gateState
		for _, sched := range scheds {
			total = total.add(gateStateOf(c, ctx, sched))
		}
		assert.Len(c, held, 3, "each scheduler sends one job")
		assert.Equal(c, gateState{waiting: 27, sent: 3, undelivered: total.undelivered}, total)
	}, time.Second*10, time.Millisecond*10)

	before := []gateState{gateStateOf(t, ctx, scheds[0]), gateStateOf(t, ctx, scheds[1])}

	// Scheduler 2 leaves. Schedulers 0 and 1 restart their cron engines,
	// which own its jobs from now on. Each restart hands their waiting
	// triggers back undeliverable, and the new engine's triggers wait on the
	// gate held by the job sent before.
	scheds[2].Cleanup(t)
	scheds[0].WaitUntilHosts(t, ctx, 2)
	scheds[1].WaitUntilHosts(t, ctx, 2)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var waiting float64
		for i, sched := range scheds[:2] {
			st := gateStateOf(c, ctx, sched)
			waiting += st.waiting
			assert.GreaterOrEqual(c, st.undelivered-before[i].undelivered, before[i].waiting,
				"scheduler %d hands back the triggers waiting before the restart", i)
			assert.InDelta(c, 1, st.sent, 0, "scheduler %d still holds its gate for the job sent before", i)
		}
		assert.InDelta(c, 30, waiting, 0, "every job of the new engines waits on a gate")
	}, time.Second*10, time.Millisecond*10)

	// Answering the held triggers releases the gates. The stream to the
	// scheduler that left is gone with its gate.
	for _, d := range held {
		if d.stream != streams[2] {
			d.stream.Result(d.id, schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
		}
	}

	// Every job is delivered, one at a time through each gate, so each is
	// answered as it comes. Then no trigger waits on or holds a gate, so none
	// is left to deliver.
	seen := make(map[string]int)
	ack := func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
		seen[resp.GetName()]++
		s.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		scheduler.Drain(ack, streams[:2]...)
		assert.Len(c, seen, 30, "every job is delivered")
	}, time.Second*10, time.Millisecond*10)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		scheduler.Drain(ack, streams[:2]...)
		for i, sched := range scheds[:2] {
			st := gateStateOf(c, ctx, sched)
			assert.Equal(c, gateState{undelivered: st.undelivered}, st, "scheduler %d holds no trigger on a gate", i)
		}
	}, time.Second*10, time.Millisecond*10)

	// A job held at the restart was delivered before it as well.
	for name, n := range seen {
		assert.Equal(t, 1, n, "%s was delivered %d times after the restart", name, n)
	}
}

// gateState is what one scheduler's gates hold of the test app's triggers.
// The cron engine's own counts leave out reminders of plain actor types.
type gateState struct {
	// waiting and sent are the triggers waiting on the gate, and those
	// holding it, sent and not answered.
	waiting, sent float64
	// undelivered counts every trigger answered undeliverable.
	undelivered float64
}

func gateStateOf(t assert.TestingT, ctx context.Context, sched *scheduler.Scheduler) gateState {
	m := sched.Metrics(t, ctx)
	return gateState{
		waiting:     m.SumWithLabels("dapr_scheduler_concurrency_pending"),
		sent:        m.SumWithLabels("dapr_scheduler_concurrency_inflight"),
		undelivered: m.SumWithLabels("dapr_scheduler_jobs_undelivered_total", "type:actor"),
	}
}

func (g gateState) add(o gateState) gateState {
	return gateState{
		waiting:     g.waiting + o.waiting,
		sent:        g.sent + o.sent,
		undelivered: g.undelivered + o.undelivered,
	}
}
