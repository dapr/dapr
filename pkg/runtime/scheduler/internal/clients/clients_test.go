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

package clients

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	securityfake "github.com/dapr/dapr/pkg/security/fake"
)

type blockingScheduler struct {
	schedulerv1pb.UnimplementedSchedulerServer
	entered chan struct{}
	release chan struct{}
}

func (b *blockingScheduler) ScheduleJob(ctx context.Context, _ *schedulerv1pb.ScheduleJobRequest) (*schedulerv1pb.ScheduleJobResponse, error) {
	b.entered <- struct{}{}
	select {
	case <-b.release:
		return new(schedulerv1pb.ScheduleJobResponse), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A call in flight to a scheduler that stays in the host list must not be
// aborted when another scheduler joins or leaves: the scheduler can commit a
// ScheduleJob whose caller sees it canceled, and the caller then schedules
// the same work again.
func Test_ReloadKeepsConnectionsOfAddressesThatStay(t *testing.T) {
	t.Parallel()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	sched := &blockingScheduler{entered: make(chan struct{}, 1), release: make(chan struct{})}
	srv := grpc.NewServer()
	schedulerv1pb.RegisterSchedulerServer(srv, sched)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	staying := lis.Addr().String()

	c := New(Options{Security: securityfake.New()})
	ctx := t.Context()

	require.NoError(t, c.Reload(ctx, []string{staying}))

	cl, done, err := c.Next(ctx)
	require.NoError(t, err)
	callErr := make(chan error, 1)
	go func() {
		_, cerr := cl.ScheduleJob(ctx, new(schedulerv1pb.ScheduleJobRequest))
		done()
		callErr <- cerr
	}()

	select {
	case <-sched.entered:
	case <-time.After(time.Second * 10):
		require.Fail(t, "timeout waiting for the call to reach the scheduler")
	}

	// A scheduler joins, then leaves again.
	require.NoError(t, c.Reload(ctx, []string{"127.0.0.1:1", staying}))
	next1, done1, err := c.Next(ctx)
	require.NoError(t, err)
	done1()
	next2, done2, err := c.Next(ctx)
	require.NoError(t, err)
	done2()
	assert.NotSame(t, next1, next2)
	assert.True(t, next1 == cl || next2 == cl, "the client of an address that stays must be kept")

	require.NoError(t, c.Reload(ctx, []string{staying}))
	next, done3, err := c.Next(ctx)
	require.NoError(t, err)
	done3()
	assert.Same(t, cl, next)

	close(sched.release)
	select {
	case err = <-callErr:
		require.NoError(t, err, "the call in flight to an address that stays must not be aborted")
	case <-time.After(time.Second * 10):
		require.Fail(t, "timeout waiting for the call in flight")
	}
}

// Reload must never block on borrowers of the previous generation: an
// in-flight RPC against a scheduler that died mid-shutdown can hang
// indefinitely (the transport still ACKs keepalives), and blocking Reload
// while holding the write lock wedges every scheduler operation in the
// runtime permanently.
func Test_ReloadDoesNotBlockOnBorrowers(t *testing.T) {
	t.Parallel()

	c := New(Options{Security: securityfake.New()})
	ctx := t.Context()

	// gRPC dials are lazy, so unreachable addresses still produce clients.
	require.NoError(t, c.Reload(ctx, []string{"127.0.0.1:1"}))

	// Borrow a client and do NOT release it (simulates a hung RPC).
	_, done, err := c.Next(ctx)
	require.NoError(t, err)

	reloaded := make(chan error, 1)
	go func() {
		reloaded <- c.Reload(ctx, []string{"127.0.0.1:2", "127.0.0.1:3"})
	}()

	select {
	case err = <-reloaded:
		require.NoError(t, err)
	case <-time.After(time.Second * 5):
		t.Fatal("Reload blocked on an unreleased borrower from the previous generation")
	}

	assert.Equal(t, []string{"127.0.0.1:2", "127.0.0.1:3"}, c.Addresses())

	// Next must serve from the new generation while the old borrow is live.
	_, done2, err := c.Next(ctx)
	require.NoError(t, err)
	done2()

	// Releasing the stale borrow after the swap must not panic.
	done()
}

func Test_NextRoundRobin(t *testing.T) {
	t.Parallel()

	c := New(Options{Security: securityfake.New()})
	ctx := t.Context()

	require.NoError(t, c.Reload(ctx, []string{"127.0.0.1:1", "127.0.0.1:2"}))

	cl1, done1, err := c.Next(ctx)
	require.NoError(t, err)
	cl2, done2, err := c.Next(ctx)
	require.NoError(t, err)
	assert.NotSame(t, cl1, cl2)
	done1()
	done2()
}
