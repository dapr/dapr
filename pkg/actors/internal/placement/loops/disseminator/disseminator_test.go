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

package disseminator

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/internal/placement/loops"
	"github.com/dapr/dapr/pkg/actors/internal/placement/loops/disseminator/inflight"
	tablefake "github.com/dapr/dapr/pkg/actors/table/fake"
	healthzfake "github.com/dapr/dapr/pkg/healthz/fake"
	schedfake "github.com/dapr/dapr/pkg/runtime/scheduler/client/fake"
	loopfake "github.com/dapr/kit/events/loop/fake"
)

// idleTransport is a placement stream which sends no orders until it is
// cancelled.
type idleTransport struct {
	ctx context.Context
}

func (i *idleTransport) Recv() (*loops.Order, error) {
	<-i.ctx.Done()
	return nil, i.ctx.Err()
}

func (i *idleTransport) SendReport(*loops.Report) error { return nil }
func (i *idleTransport) SendAck(*loops.Ack) error       { return nil }
func (i *idleTransport) CloseSend() error               { return nil }

func TestNew_PooledDisseminatorWaitsForItsNewStreamsRound(t *testing.T) {
	// A disseminator goes back to the pool when its stream closes. This one
	// served a stream whose first report was sent, and whose old type was
	// still awaiting its round.
	used := &disseminator{
		reported:      true,
		awaitingRound: map[string]struct{}{"old": {}},
	}
	loopCache = sync.Pool{New: func() any { return used }}
	t.Cleanup(func() {
		loopCache = sync.Pool{New: func() any { return new(disseminator) }}
	})

	streamCtx, streamCancel := context.WithCancel(t.Context())
	t.Cleanup(streamCancel)
	inf := inflight.New(inflight.Options{Hostname: "localhost", Port: "3500"})

	dissLoop := New(t.Context(), Options{
		Channel:              &idleTransport{ctx: streamCtx},
		StreamCancel:         streamCancel,
		PlacementLoop:        loopfake.New[loops.EventPlace](),
		ActorTable:           tablefake.New().WithTypes(func() []string { return []string{"abc"} }),
		Scheduler:            schedfake.New(),
		HTarget:              healthzfake.New(),
		DisseminationTimeout: time.Second * 30,
		Ready:                new(atomic.Bool),
		Inflight:             inf,
		Namespace:            "default",
		ID:                   "test-id",
		SchedulerPlacement:   true,
	})
	require.Same(t, used.loop, dissLoop)
	t.Cleanup(func() { used.handleShutdown(t.Context(), &loops.Shutdown{}) })

	assert.NotContains(t, used.awaitingRound, "old")

	used.handleReportHost(&loops.ReportHost{Report: &loops.Report{
		Address:    "localhost:3500",
		ActorTypes: []string{"abc"},
	}})
	resp := make(chan *loops.LookupResponse, 1)
	used.handleLookupRequest(&loops.LookupRequest{
		Request:  &api.LookupActorRequest{ActorType: "abc", ActorID: "0"},
		Context:  t.Context(),
		Response: resp,
	})

	// The new stream's snapshot leaves abc out.
	for _, order := range []*loops.Order{
		{Op: loops.OrderLock, Version: 1, Partial: true},
		{
			Op: loops.OrderUpdate, Version: 1, Partial: true,
			Versions: map[string]uint64{"other": 1},
			V2Tables: v2Tables(map[string][]string{"other": {"b:1"}}),
		},
		{Op: loops.OrderUnlock, Version: 1, Partial: true},
	} {
		require.NoError(t, used.handleOrderV2(t.Context(), &loops.StreamOrder{Order: order}))
	}
	assert.False(t, used.ready.Load())
	assert.Empty(t, resp, "the first report of a new stream did not wait for its round")
}
