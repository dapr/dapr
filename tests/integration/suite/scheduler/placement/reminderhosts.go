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

package placement

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/hashing/rendezvous"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(reminderhosts))
}

// reminderhosts asserts actor reminder triggers keep routing to the stream of
// the actor's owner host as hosts join and leave between triggers: the
// routing table must follow every change of the host set.
type reminderhosts struct {
	sched *scheduler.Scheduler
}

func (r *reminderhosts) Setup(t *testing.T) []framework.Option {
	r.sched = scheduler.New(t, scheduler.WithPlacementEnabled(true))
	return []framework.Option{
		framework.WithProcesses(r.sched),
	}
}

func (r *reminderhosts) Run(t *testing.T, ctx context.Context) {
	r.sched.WaitUntilRunning(t, ctx)

	client := r.sched.Client(t, ctx)
	streams := make(map[string]*scheduler.Stream)

	join := func(addr string) {
		streams[addr] = r.sched.WatchJobsStream(t, ctx, &schedulerv1pb.WatchJobsRequestInitial{
			AppId:                      "myapp",
			Namespace:                  "default",
			ActorTypes:                 []string{"mytype"},
			ActorAddress:               &addr,
			SupportsSchedulerPlacement: true,
			AcceptJobTypes: []schedulerv1pb.JobTargetType{
				schedulerv1pb.JobTargetType_JOB_TARGET_TYPE_ACTOR_REMINDER,
			},
		})
	}
	connected := func() {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Equal(c, len(streams), int(r.sched.Metrics(c, ctx).All()["dapr_scheduler_sidecars_connected"]))
		}, time.Second*20, time.Millisecond*10)
	}

	// Every reminder must fire on the stream of its actor's owner among the
	// hosts currently connected. Recv fails if it fires anywhere else.
	routed := func(phase string) {
		addrs := make([]string, 0, len(streams))
		for addr := range streams {
			addrs = append(addrs, addr)
		}
		table := rendezvous.New(addrs)
		for i := range 8 {
			actorID := "actor-" + strconv.Itoa(i)
			name := phase + "-" + strconv.Itoa(i)
			_, err := client.ScheduleJob(ctx, r.sched.JobNowActor(name, "default", "myapp", "mytype", actorID))
			require.NoError(t, err)

			owner, ok := table.Lookup(actorID)
			require.True(t, ok)
			resp := streams[owner].Recv()
			require.Equal(t, name, resp.GetName())
			streams[owner].Result(resp.GetId(), schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
		}
	}

	join("127.0.0.1:40001")
	join("127.0.0.1:40002")
	connected()
	routed("two")

	join("127.0.0.1:40003")
	connected()
	routed("joined")

	streams["127.0.0.1:40001"].Close()
	delete(streams, "127.0.0.1:40001")
	connected()
	routed("left")
}
