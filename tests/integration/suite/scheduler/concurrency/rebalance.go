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
// rebalance are each delivered once, though every restarted cron engine
// fires them again. Only a trigger in flight at the restart may be delivered
// a second time.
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
		scheds[i].WaitUntilStreamsConnected(t, ctx, 1)
	}

	client := scheds[0].Client(t, ctx)
	for i := range 30 {
		id := strconv.Itoa(i)
		_, err := client.ScheduleJob(ctx, scheds[0].JobNowActor("job-"+id, "default", "myapp", "mytype", "actor-"+id))
		require.NoError(t, err)
	}

	// Each scheduler sends one job it owns, holding the gate, and keeps the
	// rest waiting on it.
	type delivery struct {
		stream *scheduler.Stream
		id     uint64
	}
	held := make(map[string]delivery)
	scheduler.RecvAll(time.Second*2, func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
		held[resp.GetName()] = delivery{stream: s, id: resp.GetId()}
	}, streams...)
	require.NotEmpty(t, held)
	require.LessOrEqual(t, len(held), 3, "a gate of one on each scheduler")

	scheds[2].RestartGraceful(t, ctx)
	r.cluster.WaitUntilRunning(t, ctx)
	streams[2] = scheds[2].WatchJobsStream(t, ctx, initial)
	scheds[2].WaitUntilStreamsConnected(t, ctx, 1)
	for _, sched := range scheds {
		sched.WaitUntilLeadership(t, ctx, 3)
	}

	// Every scheduler has sent the new host list, which it does only after
	// telling its pool the cron engine restarted. Each restart on the
	// schedulers that kept running hands their waiting triggers back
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

	// Answering the held triggers releases the gates. The stream to the
	// restarted scheduler is gone with its gate.
	for _, d := range held {
		if d.stream != streams[0] && d.stream != streams[1] {
			continue
		}
		d.stream.Result(d.id, schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	}

	seen := make(map[string]int)
	scheduler.RecvAll(time.Second*3, func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
		seen[resp.GetName()]++
		s.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	}, streams...)

	for i := range 30 {
		name := "job-" + strconv.Itoa(i)
		n := seen[name]
		if _, ok := held[name]; ok {
			assert.LessOrEqual(t, n, 1, "%s was in flight at the restart and delivered again more than once", name)
			continue
		}
		assert.Equal(t, 1, n, "%s was waiting on the gate and delivered %d times", name, n)
	}
}
