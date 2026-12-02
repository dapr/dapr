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

package watchjobs

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(noprefixes))
}

// noprefixes verifies that a WatchJobs stream which accepts only actor
// reminders but names no actor type, so can never be delivered a job, is
// refused on its own. It must not disturb the streams of other namespaces.
type noprefixes struct {
	scheduler *scheduler.Scheduler
}

func (n *noprefixes) Setup(t *testing.T) []framework.Option {
	n.scheduler = scheduler.New(t)

	return []framework.Option{
		framework.WithProcesses(n.scheduler),
	}
}

func (n *noprefixes) Run(t *testing.T, ctx context.Context) {
	n.scheduler.WaitUntilRunning(t, ctx)

	client := n.scheduler.Client(t, ctx)

	bystander := n.scheduler.WatchJobsSuccess(t, ctx, &schedulerv1pb.WatchJobsRequestInitial{
		AppId: "bystander", Namespace: "other",
	})
	n.scheduler.WaitUntilSidecarsConnected(t, ctx, 1)

	remindersOnly := func(actorTypes ...string) *schedulerv1pb.WatchJobsRequestInitial {
		return &schedulerv1pb.WatchJobsRequestInitial{
			AppId: "myapp", Namespace: "default",
			AcceptJobTypes: []schedulerv1pb.JobTargetType{
				schedulerv1pb.JobTargetType_JOB_TARGET_TYPE_ACTOR_REMINDER,
			},
			ActorTypes: actorTypes,
		}
	}

	bad, err := client.WatchJobs(ctx)
	require.NoError(t, err)
	require.NoError(t, bad.Send(&schedulerv1pb.WatchJobsRequest{
		WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Initial{Initial: remindersOnly()},
	}))
	_, err = bad.Recv()
	require.ErrorContains(t, err, "actor reminders require at least one actor type")

	_, err = client.ScheduleJob(ctx, n.scheduler.JobNowJob("job-1", "other", "bystander"))
	require.NoError(t, err)
	require.Equal(t, "job-1", recv(t, bystander))

	good := n.scheduler.WatchJobsSuccess(t, ctx, remindersOnly("mytype"))
	n.scheduler.WaitUntilSidecarsConnected(t, ctx, 2)
	_, err = client.ScheduleJob(ctx, n.scheduler.JobNowActor("reminder-1", "default", "myapp", "mytype", "1"))
	require.NoError(t, err)
	require.Equal(t, "reminder-1", recv(t, good))
}

func recv(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case name := <-ch:
		return name
	case <-time.After(10 * time.Second):
		require.Fail(t, "timed out waiting for a trigger")
		return ""
	}
}
