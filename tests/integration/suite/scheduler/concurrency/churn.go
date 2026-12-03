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
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(churn))
}

// churn verifies that sidecars of another namespace connecting and
// disconnecting leave a full concurrency gate alone: the triggers waiting on
// it stay queued, and each is dispatched once the trigger ahead of it is
// acknowledged.
type churn struct {
	scheduler *scheduler.Scheduler
}

func (c *churn) Setup(t *testing.T) []framework.Option {
	c.scheduler = scheduler.New(t)
	return []framework.Option{
		framework.WithProcesses(c.scheduler),
	}
}

func (c *churn) Run(t *testing.T, ctx context.Context) {
	c.scheduler.WaitUntilRunning(t, ctx)

	client := c.scheduler.Client(t, ctx)

	stream := c.scheduler.WatchJobsStream(t, ctx, &schedulerv1.WatchJobsRequestInitial{
		AppId:      "myapp",
		Namespace:  "default",
		ActorTypes: []string{"mytype"},
		AcceptJobTypes: []schedulerv1.JobTargetType{
			schedulerv1.JobTargetType_JOB_TARGET_TYPE_ACTOR_REMINDER,
		},
		ConcurrencyLimits: []*schedulerv1.ConcurrencyLimit{
			{
				Target: &schedulerv1.ConcurrencyLimit_Actor{
					Actor: &schedulerv1.ConcurrencyLimitActor{Type: "mytype"},
				},
				MaxConcurrent: 1,
			},
		},
	})

	connected := func(n int) {
		require.EventuallyWithT(t, func(col *assert.CollectT) {
			assert.Equal(col, n, int(c.scheduler.Metrics(col, ctx).All()["dapr_scheduler_sidecars_connected"]))
		}, time.Second*20, time.Millisecond*10)
	}
	connected(1)

	const jobs = 4
	for i := range jobs {
		name := "reminder-" + strconv.Itoa(i)
		_, err := client.ScheduleJob(ctx, c.scheduler.JobNowActor(name, "default", "myapp", "mytype", name))
		require.NoError(t, err)
	}

	// The first trigger holds the only slot, the rest wait on the gate.
	resp := stream.Recv()

	for range 5 {
		other := c.scheduler.WatchJobsStream(t, ctx, &schedulerv1.WatchJobsRequestInitial{
			AppId: "otherapp", Namespace: "other",
		})
		connected(2)
		other.Close()
		connected(1)
	}

	// There is no event to wait on for a trigger that must not be sent.
	stream.NoRecv(time.Millisecond * 500)

	seen := map[string]bool{resp.GetName(): true}
	for range jobs - 1 {
		stream.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
		resp = stream.Recv()
		require.False(t, seen[resp.GetName()], "trigger %s delivered twice", resp.GetName())
		seen[resp.GetName()] = true
	}
	stream.Result(resp.GetId(), schedulerv1.WatchJobsRequestResultStatus_SUCCESS)
	require.Len(t, seen, jobs)
}
