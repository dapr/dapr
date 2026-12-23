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

package stream

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/diagridio/go-etcd-cron/api"
	apifake "github.com/diagridio/go-etcd-cron/tests/framework/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
)

// registrations records every prefix registration a stream makes with the
// cron, and how often each one was released. block, when set, holds every
// registration after the first until it is closed.
type registrations struct {
	lock     sync.Mutex
	prefixes [][]string
	released []int
	entered  chan struct{}
	block    chan struct{}
}

func (r *registrations) cron() *apifake.Fake {
	return apifake.New().WithDeliverablePrefixes(func(_ context.Context, prefixes ...string) (context.CancelCauseFunc, error) {
		r.lock.Lock()
		i := len(r.prefixes)
		r.prefixes = append(r.prefixes, prefixes)
		r.released = append(r.released, 0)
		r.lock.Unlock()

		if i > 0 && r.block != nil {
			close(r.entered)
			<-r.block
		}

		return func(error) {
			r.lock.Lock()
			defer r.lock.Unlock()
			r.released[i]++
		}, nil
	})
}

func (r *registrations) get() ([][]string, []int) {
	r.lock.Lock()
	defer r.lock.Unlock()
	return append([][]string(nil), r.prefixes...), append([]int(nil), r.released...)
}

func Test_StreamCronRestart(t *testing.T) {
	t.Parallel()

	prefixes := []string{"app||ns||app-id||"}

	t.Run("a cron restart registers the prefixes again, and the close releases both", func(t *testing.T) {
		t.Parallel()

		var reg registrations
		suite := newSuiteWithCron(t, reg.cron())

		suite.streamLoop.Enqueue(new(loops.CronRestart))
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			got, released := reg.get()
			assert.Equal(c, [][]string{prefixes, prefixes}, got)
			assert.Equal(c, []int{0, 0}, released)
		}, time.Second*5, time.Millisecond*10)

		suite.closeserver()
		suite.expectEvent(t, &loops.ConnCloseStream{StreamIDx: 123, Namespace: "ns"})
		suite.streamLoop.Close(new(loops.StreamShutdown))

		_, released := reg.get()
		assert.Equal(t, []int{1, 1}, released, "each registration is released exactly once")
	})

	t.Run("a registration completing after the stream closed is released at once", func(t *testing.T) {
		t.Parallel()

		reg := registrations{entered: make(chan struct{}), block: make(chan struct{})}
		suite := newSuiteWithCron(t, reg.cron())

		suite.streamLoop.Enqueue(new(loops.CronRestart))
		select {
		case <-reg.entered:
		case <-time.After(time.Second * 5):
			require.Fail(t, "timed out waiting for the registration with the restarted engine")
		}

		// The stream still delivers while the registration waits for the
		// new engine.
		suite.roundTrip(t, "job", 1, schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS, api.TriggerResponseResult_SUCCESS)

		suite.closeserver()
		suite.expectEvent(t, &loops.ConnCloseStream{StreamIDx: 123, Namespace: "ns"})
		_, released := reg.get()
		assert.Equal(t, []int{1, 0}, released)

		close(reg.block)
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			_, got := reg.get()
			assert.Equal(c, []int{1, 1}, got)
		}, time.Second*5, time.Millisecond*10)

		suite.streamLoop.Close(new(loops.StreamShutdown))
		_, released = reg.get()
		assert.Equal(t, []int{1, 1}, released, "each registration is released exactly once")
	})
}
