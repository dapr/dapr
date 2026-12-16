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

	// Two streams of the sidecar on every scheduler, open before the
	// rebalance.
	scheds := make([]*scheduler.Scheduler, 3)
	held := make([]*scheduler.Stream, 3)
	kept := make([]*scheduler.Stream, 3)
	for i := range scheds {
		scheds[i] = r.cluster.SchedulerN(t, i)
		held[i] = scheds[i].WatchJobsStream(t, ctx, initial)
		kept[i] = scheds[i].WatchJobsStream(t, ctx, initial)
		scheds[i].WaitUntilStreamsConnected(t, ctx, 2)
	}

	// The schedulers that keep running restart their cron engines when the
	// third leaves and when it joins again. The streams to them stay open.
	scheds[2].RestartGraceful(t, ctx)
	r.cluster.WaitUntilRunning(t, ctx)
	kept[2] = scheds[2].WatchJobsStream(t, ctx, initial)
	scheds[2].WaitUntilStreamsConnected(t, ctx, 1)
	for _, sched := range scheds {
		sched.WaitUntilLeadership(t, ctx, 3)
	}

	client := scheds[0].Client(t, ctx)
	for i := range 20 {
		id := strconv.Itoa(i)
		_, err := client.ScheduleJob(ctx, scheds[0].JobNowActor("job-"+id, "default", "myapp", "mytype", "actor-"+id))
		require.NoError(t, err)
	}

	// The jobs are spread over both streams. Those on the first stream of
	// the schedulers that kept running are left unanswered.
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
	scheduler.RecvAll(time.Second*2, recv, held[0], held[1], kept[0], kept[1], kept[2])
	require.NotEmpty(t, onHeld, "no job went to the first streams")

	// Closing the first streams hands their jobs back undeliverable. The
	// restarted engines deliver them again on the streams that stayed open.
	held[0].Close()
	held[1].Close()
	scheduler.RecvAll(time.Second*5, recv, kept...)

	for name := range onHeld {
		assert.True(t, onKept[name], "%s was not delivered again on the open stream", name)
	}
}
