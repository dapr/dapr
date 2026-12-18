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

package namespaces

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/dapr/dapr/pkg/placement/internal/loops"
	v1pb "github.com/dapr/dapr/pkg/proto/placement/v1"
	"github.com/dapr/kit/events/loop/fake"
)

type fakeChannel struct {
	grpc.ServerStream

	ctx   context.Context
	gate  chan struct{}
	sends atomic.Int32
}

// Context is called by the disseminator when it adds the stream: gate holds
// the disseminator there.
func (f *fakeChannel) Context() context.Context {
	if f.gate != nil {
		<-f.gate
	}
	return f.ctx
}

func (f *fakeChannel) Send(*v1pb.PlacementOrder) error {
	f.sends.Add(1)
	return nil
}

func (f *fakeChannel) Recv() (*v1pb.Host, error) {
	<-f.ctx.Done()
	return nil, context.Cause(f.ctx)
}

func newFakeConn(t *testing.T, gate chan struct{}) (*fakeChannel, *loops.ConnAdd) {
	t.Helper()

	ctx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(nil) })

	ch := &fakeChannel{ctx: ctx, gate: gate}
	return ch, &loops.ConnAdd{
		InitialHost: &v1pb.Host{Id: "app", Namespace: "ns"},
		Channel:     ch,
		Cancel:      cancel,
	}
}

// Shutdown must not wait for a disseminator to work through the reports
// which are still in its queue: every one of them from a host without actor
// types is otherwise answered with a table push before placement can exit.
func TestHandleShutdown_DropsDisseminatorBacklog(t *testing.T) {
	n := &namespaces{
		loop:              fake.New[loops.EventNamespace](),
		disseminators:     make(map[string]*disseminatorLoop),
		replicationFactor: 1,
	}

	first, addFirst := newFakeConn(t, nil)
	require.NoError(t, n.handleAdd(t.Context(), addFirst))

	// A host without actor types is answered with one table push: lock,
	// update, unlock.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(3), first.sends.Load())
	}, time.Second*10, time.Millisecond*10)

	// Hold the disseminator in the add of a second stream, so that all which
	// follows is still queued when the shutdown starts.
	gate := make(chan struct{})
	_, addSecond := newFakeConn(t, gate)
	require.NoError(t, n.handleAdd(t.Context(), addSecond))

	for range 1000 {
		require.NoError(t, n.handleReportedHost(&loops.ReportedHost{
			StreamIDx: 0,
			Host: &v1pb.Host{
				Id: "app", Namespace: "ns",
				Operation: v1pb.HostOperation_REPORT,
			},
		}))
	}

	closing := n.disseminators["ns"].closing

	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(t, n.handleShutdown(&loops.Shutdown{
			Error: errors.New("shutting down"),
		}))
	}()

	require.Eventually(t, closing.Load, time.Second*10, time.Millisecond*10)
	close(gate)

	select {
	case <-done:
	case <-time.After(time.Second * 10):
		require.Fail(t, "shutdown did not return")
	}

	assert.Equal(t, int32(3), first.sends.Load(), "queued reports were answered during shutdown")
}
