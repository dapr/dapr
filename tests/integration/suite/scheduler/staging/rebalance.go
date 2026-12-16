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

package staging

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

// rebalance checks a job handed back undeliverable after a scheduler
// rebalance is delivered on a stream that stayed open across it. A restarted
// cron engine starts with no deliverable prefixes, so each open stream
// registers its prefixes again; otherwise the engine stages the job until the
// sidecar opens a new stream.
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
	}

	// Two streams of the sidecar on schedulers 0 and 1, in their pools before
	// the rebalance.
	scheds := []*scheduler.Scheduler{r.cluster.SchedulerN(t, 0), r.cluster.SchedulerN(t, 1)}
	held := make([]*scheduler.Stream, 2)
	kept := make([]*scheduler.Stream, 2)
	for i, sched := range scheds {
		held[i] = sched.WatchJobsStream(t, ctx, initial)
		kept[i] = sched.WatchJobsStream(t, ctx, initial)
		sched.WaitUntilStreamsConnected(t, ctx, 2)
	}

	// Scheduler 2 leaves, and schedulers 0 and 1 restart their cron engines.
	// The streams to them stay open.
	r.cluster.SchedulerN(t, 2).Cleanup(t)
	for _, sched := range scheds {
		sched.WaitUntilHosts(t, ctx, 2)
	}

	client := scheds[0].Client(t, ctx)
	var wg sync.WaitGroup
	for i := range 20 {
		id := strconv.Itoa(i)
		wg.Go(func() {
			_, err := client.ScheduleJob(ctx, scheds[0].JobNowActor("job-"+id, "default", "myapp", "mytype", "actor-"+id))
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	require.False(t, t.Failed())

	// The jobs are spread over both streams. Those on the first streams are
	// left unanswered.
	onHeld := make(map[string]bool)
	onKept := make(map[string]bool)
	recv := func(s *scheduler.Stream, resp *schedulerv1.WatchJobsResponse) {
		if s == held[0] || s == held[1] {
			onHeld[resp.GetName()] = true
			return
		}
		onKept[resp.GetName()] = true
		s.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		scheduler.Drain(recv, held[0], held[1], kept[0], kept[1])
		assert.Equal(c, 20, len(onHeld)+len(onKept), "every job is delivered")
	}, time.Second*10, time.Millisecond*10)
	require.NotEmpty(t, onHeld, "no job went to the first streams")

	// Closing the first streams hands their jobs back undeliverable. The
	// restarted engines deliver them again on the streams that stayed open.
	held[0].Close()
	held[1].Close()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		scheduler.Drain(recv, kept...)
		for name := range onHeld {
			assert.True(c, onKept[name], "%s was not delivered again on the open stream", name)
		}
	}, time.Second*10, time.Millisecond*10)
}
