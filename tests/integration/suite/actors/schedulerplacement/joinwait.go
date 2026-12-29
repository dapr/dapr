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

package schedulerplacement

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(joinwait))
}

// joinwait asserts that a joining daprd waits for the round which places the
// actor types it reports. The scheduler sends a joining stream a snapshot
// without those types, and places them in a round of their own. Here a round
// in flight holds the type, so that round waits for it. Until it completes,
// the daprd is not ready, and an actor call waits instead of failing with no
// address for the actor.
type joinwait struct {
	sched *scheduler.Scheduler
	daprd *daprd.Daprd
}

func (j *joinwait) Setup(t *testing.T) []framework.Option {
	handler := http.NewServeMux()
	handler.HandleFunc("/dapr/config", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"entities": ["abc"]}`))
	})
	handler.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler.HandleFunc("/actors/abc/", func(http.ResponseWriter, *http.Request) {})
	srv := prochttp.New(t, prochttp.WithHandler(handler))

	// The held round stays in flight until the fake host leaves.
	j.sched = scheduler.New(t,
		scheduler.WithPlacementEnabled(true),
		scheduler.WithPlacementDisseminateTimeout(time.Second*30),
	)
	j.daprd = daprd.New(t,
		daprd.WithInMemoryActorStateStore("mystore"),
		daprd.WithAppPort(srv.Port()),
		daprd.WithScheduler(j.sched),
	)

	return []framework.Option{
		framework.WithProcesses(j.sched, srv),
	}
}

func (j *joinwait) Run(t *testing.T, ctx context.Context) {
	j.sched.WaitUntilRunning(t, ctx)

	// A capable jobs stream makes the scheduler take placement leadership.
	j.sched.WatchJobsSuccess(t, ctx, &schedulerv1pb.WatchJobsRequestInitial{
		AppId:                      "capable-sidecar",
		Namespace:                  "default",
		SupportsSchedulerPlacement: true,
	})

	// A fake host joins with abc and acks its snapshot, but not the LOCK of
	// the round which places abc on it, so that round holds abc.
	var leave context.CancelFunc
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		sctx, cancel := context.WithCancel(ctx)
		held := func() bool {
			stream, err := j.sched.Client(t, ctx).ReportActorTypes(sctx)
			if !assert.NoError(c, err) {
				return false
			}
			if !assert.NoError(c, stream.Send(&schedulerv1pb.ReportActorTypesRequest{
				Msg: &schedulerv1pb.ReportActorTypesRequest_Report{Report: &schedulerv1pb.ActorHost{
					Address:    "127.0.0.1:40001",
					AppId:      "fake",
					Namespace:  "default",
					ActorTypes: []string{"abc"},
				}},
			})) {
				return false
			}
			for {
				order, err := stream.Recv()
				if !assert.NoError(c, err) {
					return false
				}
				if len(order.GetActorTypes()) > 0 {
					return assert.Equal(c, schedulerv1pb.Operation_OPERATION_LOCK, order.GetOperation()) &&
						assert.Equal(c, []string{"abc"}, order.GetActorTypes())
				}
				if !assert.NoError(c, stream.Send(&schedulerv1pb.ReportActorTypesRequest{
					Msg: &schedulerv1pb.ReportActorTypesRequest_Ack{Ack: &schedulerv1pb.PlacementOrderAck{
						Operation: order.GetOperation(),
						Seq:       order.GetSeq(),
					}},
				})) {
					return false
				}
			}
		}()
		if !held {
			cancel()
			return
		}
		leave = cancel
	}, time.Second*20, time.Millisecond*100)
	t.Cleanup(leave)

	// The daprd joins with abc while the held round holds it.
	j.daprd.Run(t, ctx)
	t.Cleanup(func() { j.daprd.Cleanup(t) })
	j.daprd.WaitUntilTCPReady(t, ctx)

	// Its snapshot has completed.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		unlocks := j.daprd.Metrics(c, ctx).SumWithLabels("dapr_runtime_actor_table_operation_recv_total", "operation:unlock")
		assert.GreaterOrEqual(c, unlocks, float64(1))
	}, time.Second*20, time.Millisecond*10)

	httpClient := client.HTTP(t)

	type result struct {
		code int
		body string
	}
	resCh := make(chan result, 1)
	go func() {
		url := fmt.Sprintf("http://%s/v1.0/actors/abc/0/timers/foo", j.daprd.HTTPAddress())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(`{"dueTime":"1h"}`))
		if err != nil {
			resCh <- result{body: err.Error()}
			return
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			resCh <- result{body: err.Error()}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		resCh <- result{code: resp.StatusCode, body: string(body)}
	}()

	// abc is not placed on the daprd: the call waits and it is not ready.
	select {
	case res := <-resCh:
		require.Fail(t, "the actor call returned before its actor type was placed", "%d: %s", res.code, res.body)
	case <-time.After(time.Second * 2):
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s/v1.0/healthz", j.daprd.HTTPAddress()), nil)
	require.NoError(t, err)
	resp, err := httpClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.NotEqual(t, http.StatusNoContent, resp.StatusCode, "daprd was ready before its actor type was placed")

	// The fake host leaves: the held round completes, and the next one
	// places abc on the daprd.
	leave()

	select {
	case res := <-resCh:
		require.Equal(t, http.StatusNoContent, res.code, res.body)
	case <-time.After(time.Second * 20):
		require.Fail(t, "the actor call did not return once its actor type was placed")
	}

	j.daprd.WaitUntilRunning(t, ctx)
}
