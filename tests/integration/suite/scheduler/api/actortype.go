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

package api

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	schedulerv1 "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(actortype))
}

// actortype asserts that an actor type which cannot be delimited in a job
// key ("T||x", "T|") is rejected both when scheduling a reminder and when a
// stream declares the types it hosts. The key of such a reminder starts with
// the deliverable prefix registered for "T" while it is routed by its exact
// type, so it would never be delivered yet be retried without end. The
// delimiter remains allowed in the actor ID.
type actortype struct {
	scheduler *scheduler.Scheduler
}

func (a *actortype) Setup(t *testing.T) []framework.Option {
	a.scheduler = scheduler.New(t)

	return []framework.Option{
		framework.WithProcesses(a.scheduler),
	}
}

func (a *actortype) Run(t *testing.T, ctx context.Context) {
	a.scheduler.WaitUntilRunning(t, ctx)

	client := a.scheduler.Client(t, ctx)
	etcd := a.scheduler.ETCDClient(t, ctx)
	triggered := a.scheduler.WatchJobsSuccess(t, ctx, &schedulerv1.WatchJobsRequestInitial{
		AppId: "appid", Namespace: "default", ActorTypes: []string{"T"},
	})
	a.scheduler.WaitUntilSidecarsConnected(t, ctx, 1)

	invalidArgument := func(t *testing.T, err error) {
		t.Helper()
		s, ok := status.FromError(err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, codes.InvalidArgument, s.Code())
		assert.Contains(t, s.Message(), "actor type")
	}

	t.Run("schedule on an actor type which cannot be delimited is rejected", func(t *testing.T) {
		for _, actorType := range []string{"T||x", "T|"} {
			_, err := client.ScheduleJob(ctx, a.scheduler.JobNowActor("reminder", "default", "appid", actorType, "x"))
			invalidArgument(t, err)
		}
		assert.Empty(t, a.scheduler.EtcdJobs(t, ctx))
	})

	t.Run("the delimiter in the actor ID is delivered", func(t *testing.T) {
		_, err := client.ScheduleJob(ctx, a.scheduler.JobNowActor("reminder", "default", "appid", "T", "a||b"))
		require.NoError(t, err)
		select {
		case name := <-triggered:
			assert.Equal(t, "reminder", name)
		case <-time.After(time.Second * 10):
			assert.Fail(t, "reminder was not delivered")
		}
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			resp, gerr := etcd.Get(ctx, "dapr/jobs", clientv3.WithPrefix())
			if assert.NoError(c, gerr) {
				assert.Empty(c, resp.Kvs)
			}
		}, time.Second*10, time.Millisecond*10)
	})

	t.Run("a stream hosting an actor type which cannot be delimited is rejected", func(t *testing.T) {
		for _, actorType := range []string{"T||x", "T|"} {
			stream, err := client.WatchJobs(ctx)
			require.NoError(t, err)
			require.NoError(t, stream.Send(&schedulerv1.WatchJobsRequest{
				WatchJobRequestType: &schedulerv1.WatchJobsRequest_Initial{
					Initial: &schedulerv1.WatchJobsRequestInitial{
						AppId: "appid", Namespace: "default", ActorTypes: []string{"T", actorType},
					},
				},
			}))
			_, err = stream.Recv()
			invalidArgument(t, err)
		}
	})

	metrics := a.scheduler.Metrics(t, ctx).All()
	assert.InDelta(t, float64(0), metrics["dapr_scheduler_jobs_undelivered_total|type:actor"], 0, "no reminder was retried as undeliverable")
}
