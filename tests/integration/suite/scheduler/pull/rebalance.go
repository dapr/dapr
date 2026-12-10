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
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler/cluster"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(rebalance))
}

// rebalance checks a pull trigger parked across a scheduler rebalance is
// delivered once, though the restarted cron engine fires it again.
type rebalance struct {
	cluster *cluster.Cluster
}

func (r *rebalance) Setup(t *testing.T) []framework.Option {
	r.cluster = cluster.New(t, cluster.WithCount(3))
	return []framework.Option{
		framework.WithProcesses(r.cluster),
	}
}

func (r *rebalance) Run(t *testing.T, ctx context.Context) {
	r.cluster.WaitUntilRunning(t, ctx)

	sched := r.cluster.SchedulerN(t, 0)
	stream := sched.WatchJobsStream(t, ctx, sidecar("addr-1", free(1)))
	sched.WaitUntilSidecarsConnected(t, ctx, 1)

	// Scheduler 0 sends one of the jobs it owns to the one slot and parks the rest.
	client := sched.Client(t, ctx)
	for i := range 30 {
		id := strconv.Itoa(i)
		_, err := client.ScheduleJob(ctx, sched.JobNowPull("job-"+id, namespace, appID, actorType, "instance"+id+"::0"))
		require.NoError(t, err)
	}
	first := stream.Recv()
	stream.Result(first.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	stream.NoRecv(time.Second)

	r.cluster.SchedulerN(t, 2).RestartGraceful(t, ctx)
	r.cluster.WaitUntilRunning(t, ctx)
	sched.WaitUntilLeadership(t, ctx, 3)
	// Each engine restart on scheduler 0 hands its parked triggers back
	// undeliverable, so wait until that count stops moving.
	var last float64
	var since time.Time
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		n := sched.Metrics(c, ctx).SumWithLabels("dapr_scheduler_jobs_undelivered_total", "type:actor")
		if n != last {
			last, since = n, time.Now()
		}
		assert.Positive(c, n)
		assert.GreaterOrEqual(c, time.Since(since), time.Second*3)
	}, time.Second*30, time.Millisecond*100)

	stream.PullSlots(actorType, 100)
	seen := map[string]int{first.GetName(): 1}
	for {
		resp, ok := stream.TryRecv(time.Second * 3)
		if !ok {
			break
		}
		seen[resp.GetName()]++
		stream.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	}
	require.Greater(t, len(seen), 1, "the parked triggers were delivered")
	for name, n := range seen {
		assert.Equal(t, 1, n, "%s was delivered more than once", name)
	}
}
