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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(unprobed))
}

// unprobed asserts the scheduler advertises its placement leader even while
// sidecars keep reporting placement addresses it has not probed yet. A probe
// of an address nothing answers on takes seconds, so a new address reported
// more often than that leaves one unprobed at the end of every detection
// refresh. Probing needs mTLS.
type unprobed struct {
	sentry *sentry.Sentry
	sched  *scheduler.Scheduler
}

func (u *unprobed) Setup(t *testing.T) []framework.Option {
	u.sentry = sentry.New(t)
	u.sched = scheduler.New(t,
		scheduler.WithSentry(u.sentry),
		scheduler.WithID("dapr-scheduler-server-0"),
		scheduler.WithPlacementEnabled(true),
	)
	return []framework.Option{
		framework.WithProcesses(u.sentry, u.sched),
	}
}

func (u *unprobed) Run(t *testing.T, ctx context.Context) {
	u.sentry.WaitUntilRunning(t, ctx)
	u.sched.WaitUntilRunning(t, ctx)

	client := u.sched.ClientMTLS(t, ctx, "myapp")

	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	// Every stream reports one more address nothing listens on, and stays
	// open. The first one arrives before any leader was advertised.
	go func() {
		ticker := time.NewTicker(time.Millisecond * 500)
		defer ticker.Stop()
		for i := 1; ; i++ {
			stream, err := client.WatchJobs(ctx)
			if err == nil {
				err = stream.Send(&schedulerv1pb.WatchJobsRequest{
					WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Initial{
						Initial: &schedulerv1pb.WatchJobsRequestInitial{
							AppId:                      "myapp",
							Namespace:                  "default",
							SupportsSchedulerPlacement: true,
							PlacementAddresses:         []string{fmt.Sprintf("127.0.0.%d:1", i)},
						},
					},
				})
			}
			if ctx.Err() != nil {
				done <- nil
				return
			}
			if err != nil {
				done <- err
				return
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				done <- nil
				return
			}
		}
	}()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 1, int(u.sched.Metrics(c, ctx).All()["dapr_scheduler_placement_leader"]))
	}, time.Second*20, time.Millisecond*50)
}
