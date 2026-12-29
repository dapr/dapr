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

package connector

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	"github.com/dapr/dapr/pkg/config"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	clusterfake "github.com/dapr/dapr/pkg/runtime/scheduler/internal/cluster/fake"
	"github.com/dapr/dapr/pkg/runtime/scheduler/internal/loops"
	wfenginefake "github.com/dapr/dapr/pkg/runtime/wfengine/fake"
	"github.com/dapr/kit/events/loop"
	"github.com/dapr/kit/logger"
)

const (
	testActorType = "mytype"
	sched0        = "sched-0"
	sched1        = "sched-1"
)

// testHost is a fake scheduler host: one client, its connection and the
// streams opened on it.
type testHost struct {
	client *clusterfake.Client
	closed atomic.Bool

	lock    sync.Mutex
	streams []context.Context
	opened  chan struct{}
	results chan schedulerv1pb.WatchJobsRequestResultStatus
}

// newTestHost returns a host whose first stream delivers the given jobs.
func newTestHost(jobs ...*schedulerv1pb.WatchJobsResponse) *testHost {
	h := &testHost{
		opened:  make(chan struct{}, 16),
		results: make(chan schedulerv1pb.WatchJobsRequestResultStatus, 16),
	}

	jobCh := make(chan *schedulerv1pb.WatchJobsResponse, len(jobs))
	for _, job := range jobs {
		jobCh <- job
	}

	h.client = clusterfake.NewClient().WithWatchJobs(
		func(ctx context.Context, _ ...grpc.CallOption) (schedulerv1pb.Scheduler_WatchJobsClient, error) {
			h.lock.Lock()
			h.streams = append(h.streams, ctx)
			h.lock.Unlock()
			h.opened <- struct{}{}

			return clusterfake.NewStream().
				WithContext(ctx).
				WithRecv(func() (*schedulerv1pb.WatchJobsResponse, error) {
					select {
					case job := <-jobCh:
						return job, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}).
				WithSend(func(req *schedulerv1pb.WatchJobsRequest) error {
					if res := req.GetResult(); res != nil {
						h.results <- res.GetStatus()
					}
					return nil
				}), nil
		},
	)

	return h
}

func (h *testHost) close() { h.closed.Store(true) }

func (h *testHost) streamCtx(t *testing.T, i int) context.Context {
	t.Helper()
	h.lock.Lock()
	defer h.lock.Unlock()
	require.Greater(t, len(h.streams), i)
	return h.streams[i]
}

func (h *testHost) streamCount() int {
	h.lock.Lock()
	defer h.lock.Unlock()
	return len(h.streams)
}

func connectEvent(supportsPull bool, hosts map[string]*testHost, addrs ...string) *loops.Connect {
	e := &loops.Connect{SupportsPullSlots: supportsPull}
	for _, addr := range addrs {
		e.Clients = append(e.Clients, hosts[addr].client)
		e.CloseConns = append(e.CloseConns, hosts[addr].close)
		e.Addresses = append(e.Addresses, addr)
	}
	return e
}

func waitFor[T any](t *testing.T, ch <-chan T, msg string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Second * 10):
		require.Fail(t, "timeout waiting for "+msg)
		var zero T
		return zero
	}
}

func newHostChangeLoop(t *testing.T, callReminder func(context.Context, *actorapi.Reminder) error) loop.Interface[loops.EventConn] {
	t.Helper()

	rtr := routerfake.New().WithCallReminderFn(callReminder)
	l := loop.New[loops.EventConn](1024).NewLoop(&connector{
		actors: actorsfake.New().WithRouter(func(context.Context) (router.Interface, error) {
			return rtr, nil
		}),
		wfEngine: wfenginefake.New(),
	})

	errCh := make(chan error)
	go func() { errCh <- l.Run(t.Context()) }()
	t.Cleanup(func() {
		select {
		case <-time.After(time.Second * 5):
			require.Fail(t, "timeout waiting for loop to close")
		case err := <-errCh:
			require.NoError(t, err)
		}
	})

	l.Enqueue(&loops.Reconnect{ActorTypes: new([]string{testActorType})})

	return l
}

func reminderJob() *schedulerv1pb.WatchJobsResponse {
	return &schedulerv1pb.WatchJobsResponse{
		Name: "start",
		Id:   1,
		Metadata: &schedulerv1pb.JobMetadata{
			Target: &schedulerv1pb.JobTargetMetadata{
				Type: &schedulerv1pb.JobTargetMetadata_Actor{
					Actor: &schedulerv1pb.TargetActorReminder{
						Type: testActorType,
						Id:   "instance-1",
					},
				},
			},
		},
	}
}

// Test_Connect_keepsInflightJobOfHostThatStays pins that a new scheduler host
// list does not cancel a job a stream is delivering when the stream's host is
// still in the list. The job's handler can be a whole workflow turn: when it
// was canceled while creating an activity reminder, the scheduler kept the
// reminder, the turn ran again and scheduled the activity a second time under
// a new task execution ID, and the activity ran twice at once.
func Test_Connect_keepsInflightJobOfHostThatStays(t *testing.T) {
	t.Parallel()

	inflight := make(chan context.Context, 1)
	release := make(chan struct{})
	l := newHostChangeLoop(t, func(ctx context.Context, _ *actorapi.Reminder) error {
		inflight <- ctx
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	first := map[string]*testHost{sched0: newTestHost(reminderJob())}
	l.Enqueue(connectEvent(false, first, sched0))
	jobCtx := waitFor(t, inflight, "the job to be in flight")

	// sched-1 joins. The hosts loop dials every address of the new list.
	second := map[string]*testHost{sched0: newTestHost(), sched1: newTestHost()}
	l.Enqueue(connectEvent(false, second, sched0, sched1))
	waitFor(t, second[sched1].opened, "the stream to the host that joined")

	require.NoError(t, jobCtx.Err(), "the job in flight on a host that stays must not be canceled")
	require.NoError(t, first[sched0].streamCtx(t, 0).Err(), "the stream to a host that stays must be kept")
	assert.False(t, first[sched0].closed.Load(), "the connection to a host that stays must be kept")
	assert.True(t, second[sched0].closed.Load(), "the connection dialed again to a host that stays must be closed")
	assert.Equal(t, 0, second[sched0].streamCount(), "no second stream to a host that stays")

	close(release)
	assert.Equal(t, schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS,
		waitFor(t, first[sched0].results, "the result of the job"),
		"the job's result goes back on the stream that delivered it")

	l.Close(new(loops.Close))

	assert.True(t, first[sched0].closed.Load())
	assert.True(t, second[sched1].closed.Load())
}

func Test_Connect_closesStreamsOfHostThatLeaves(t *testing.T) {
	t.Parallel()

	l := newHostChangeLoop(t, func(context.Context, *actorapi.Reminder) error { return nil })

	first := map[string]*testHost{sched0: newTestHost(), sched1: newTestHost()}
	l.Enqueue(connectEvent(false, first, sched0, sched1))
	waitFor(t, first[sched0].opened, "the stream to sched-0")
	waitFor(t, first[sched1].opened, "the stream to sched-1")

	second := map[string]*testHost{sched1: newTestHost()}
	l.Enqueue(connectEvent(false, second, sched1))
	waitFor(t, first[sched0].streamCtx(t, 0).Done(), "the stream to the host that left to close")
	assert.Eventually(t, first[sched0].closed.Load, time.Second*10, time.Millisecond*10,
		"the connection to a host that left must be closed")
	assert.Eventually(t, second[sched1].closed.Load, time.Second*10, time.Millisecond*10)

	require.NoError(t, first[sched1].streamCtx(t, 0).Err(), "the stream to a host that stays must be kept")
	assert.False(t, first[sched1].closed.Load())
	assert.Equal(t, 0, second[sched1].streamCount())

	l.Close(new(loops.Close))

	assert.True(t, first[sched1].closed.Load())
}

func Test_Connect_replacesStreamsWhenPullSupportChanges(t *testing.T) {
	t.Parallel()

	l := newHostChangeLoop(t, func(context.Context, *actorapi.Reminder) error { return nil })

	first := map[string]*testHost{sched0: newTestHost()}
	l.Enqueue(connectEvent(false, first, sched0))
	waitFor(t, first[sched0].opened, "the stream to sched-0")

	second := map[string]*testHost{sched0: newTestHost()}
	l.Enqueue(connectEvent(true, second, sched0))
	waitFor(t, second[sched0].opened, "the new stream to sched-0")

	require.Error(t, first[sched0].streamCtx(t, 0).Err())
	assert.True(t, first[sched0].closed.Load())
	assert.False(t, second[sched0].closed.Load())

	l.Close(new(loops.Close))

	assert.True(t, second[sched0].closed.Load())
}

func Test_Reconnect_restartsStreamsOfEveryHost(t *testing.T) {
	t.Parallel()

	l := newHostChangeLoop(t, func(context.Context, *actorapi.Reminder) error { return nil })

	hosts := map[string]*testHost{sched0: newTestHost(), sched1: newTestHost()}
	l.Enqueue(connectEvent(false, hosts, sched0, sched1))
	waitFor(t, hosts[sched0].opened, "the stream to sched-0")
	waitFor(t, hosts[sched1].opened, "the stream to sched-1")

	l.Enqueue(&loops.Reconnect{AppTarget: new(true)})
	waitFor(t, hosts[sched0].opened, "the new stream to sched-0")
	waitFor(t, hosts[sched1].opened, "the new stream to sched-1")

	for _, h := range hosts {
		require.Error(t, h.streamCtx(t, 0).Err())
		require.NoError(t, h.streamCtx(t, 1).Err())
		assert.False(t, h.closed.Load(), "a reconnect keeps the connections")
	}

	l.Close(new(loops.Close))

	for _, h := range hosts {
		assert.True(t, h.closed.Load())
	}
}

type syncBuffer struct {
	lock sync.Mutex
	buf  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.lock.Lock()
	defer b.lock.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.lock.Lock()
	defer b.lock.Unlock()
	return b.buf.String()
}

// Test_Connect_pullUnsupportedWarningNamesEverySchedulerOnce pins that the
// warning that pull dispatch is off names every scheduler of the host list
// once, in one line, now that each host has its own cluster. The cluster's
// logger is captured as well, so that a warning from each host's cluster
// would be counted.
//
//nolint:paralleltest // It replaces the output of package loggers.
func Test_Connect_pullUnsupportedWarningNamesEverySchedulerOnce(t *testing.T) {
	out := new(syncBuffer)
	for _, l := range []logger.Logger{log, logger.NewLogger("dapr.runtime.scheduler.cluster")} {
		l.SetOutput(out)
		t.Cleanup(func() { l.SetOutput(os.Stdout) })
	}

	rtr := routerfake.New()
	l := loop.New[loops.EventConn](1024).NewLoop(&connector{
		actors: actorsfake.New().WithRouter(func(context.Context) (router.Interface, error) {
			return rtr, nil
		}),
		wfEngine:     wfenginefake.New(),
		workflowSpec: &config.WorkflowSpec{ActivityDispatchMode: new(config.ActivityDispatchModePull)},
	})
	errCh := make(chan error)
	go func() { errCh <- l.Run(t.Context()) }()

	l.Enqueue(&loops.Reconnect{ActorTypes: new([]string{testActorType})})

	const sched2 = "sched-2"
	hosts := map[string]*testHost{sched0: newTestHost(), sched1: newTestHost(), sched2: newTestHost()}
	// Two streams to each scheduler, as the hosts loop dials them.
	l.Enqueue(connectEvent(false, hosts, sched2, sched0, sched1, sched2, sched0, sched1))
	for _, h := range hosts {
		waitFor(t, h.opened, "the first stream")
		waitFor(t, h.opened, "the second stream")
	}

	l.Close(new(loops.Close))
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(time.Second * 5):
		require.Fail(t, "timeout waiting for loop to close")
	}

	var warnings []string
	for line := range strings.SplitSeq(out.String(), "\n") {
		if strings.Contains(line, "Pull activity dispatch is configured but not every scheduler") {
			warnings = append(warnings, line)
		}
	}
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "[sched-0 sched-1 sched-2]")
}
