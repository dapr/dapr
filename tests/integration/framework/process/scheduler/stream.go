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

package scheduler

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
)

// Stream is a WatchJobs stream standing in for a sidecar: the test receives
// each trigger and answers it explicitly. Pull demands the scheduler sends
// are kept apart from triggers. The test grants pull slots with Grant, or
// gives the stream free slots with Slots, which it then grants the way a
// sidecar does.
type Stream struct {
	t      *testing.T
	stream schedulerv1pb.Scheduler_WatchJobsClient
	ch     chan *schedulerv1pb.WatchJobsResponse
	cancel context.CancelFunc

	sendLock sync.Mutex

	lock     sync.Mutex
	demands  []*schedulerv1pb.PullDemand
	demanded chan struct{}
	slots    map[string]*streamSlots
}

// streamSlots is a stream's pull slots of one actor type: free to grant, and
// granted but not yet used by a delivery.
type streamSlots struct {
	free    uint32
	granted uint32
	demand  *schedulerv1pb.PullDemand
}

func (s *Scheduler) WatchJobsStream(t *testing.T, ctx context.Context, initial *schedulerv1pb.WatchJobsRequestInitial) *Stream {
	t.Helper()

	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	stream, err := s.Client(t, ctx).WatchJobs(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&schedulerv1pb.WatchJobsRequest{
		WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Initial{Initial: initial},
	}))

	st := &Stream{
		t:        t,
		stream:   stream,
		ch:       make(chan *schedulerv1pb.WatchJobsResponse, 10),
		cancel:   cancel,
		demanded: make(chan struct{}, 1),
		slots:    make(map[string]*streamSlots),
	}
	go func() {
		defer close(st.ch)
		for {
			resp, err := stream.Recv()
			if err != nil {
				return
			}
			if d := resp.GetPullDemand(); d != nil {
				st.handleDemand(d)
				continue
			}
			if resp.GetGranted() {
				st.lock.Lock()
				st.slotsOf(resp.GetMetadata().GetTarget().GetActor().GetType()).delivered()
				st.lock.Unlock()
			}
			st.ch <- resp
		}
	}()

	return st
}

// Recv returns the next trigger delivered on the stream.
func (s *Stream) Recv() *schedulerv1pb.WatchJobsResponse {
	s.t.Helper()
	select {
	case resp, ok := <-s.ch:
		require.True(s.t, ok, "stream closed")
		return resp
	case <-time.After(time.Second * 10):
		require.Fail(s.t, "timed out waiting for a trigger")
		return nil
	}
}

// NoRecv fails if a trigger is delivered on the stream within d.
func (s *Stream) NoRecv(d time.Duration) {
	s.t.Helper()
	select {
	case resp, ok := <-s.ch:
		if ok {
			require.Fail(s.t, "unexpected trigger", resp.GetName())
		}
	case <-time.After(d):
	}
}

// NothingDelivered fails if a trigger is waiting to be received. Triggers and
// demands are taken off the stream in the order they were sent, so after
// WaitDemand it shows nothing was delivered before that demand.
func (s *Stream) NothingDelivered() {
	s.t.Helper()
	select {
	case resp, ok := <-s.ch:
		if ok {
			require.Fail(s.t, "unexpected trigger", resp.GetName())
		}
	default:
	}
}

func (s *Stream) Result(id uint64, status schedulerv1pb.WatchJobsRequestResultStatus) {
	s.t.Helper()
	s.send(&schedulerv1pb.WatchJobsRequest{WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Result{
		Result: &schedulerv1pb.WatchJobsRequestResult{Id: id, Status: status},
	}})
}

// ResultFor answers a pull reminder by reference, as a sidecar does for one
// delivered on an earlier stream.
func (s *Stream) ResultFor(ref *schedulerv1pb.ActorReminderRef, status schedulerv1pb.WatchJobsRequestResultStatus) {
	s.t.Helper()
	s.send(&schedulerv1pb.WatchJobsRequest{WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Result{
		Result: &schedulerv1pb.WatchJobsRequestResult{Reminder: ref, Status: status},
	}})
}

// Grant grants the scheduler count pull slots of actorType on the stream.
func (s *Stream) Grant(actorType string, count uint32) {
	s.t.Helper()
	s.send(grant(actorType, count))
}

// Slots gives the stream n more free pull slots of actorType. It grants them
// as a sidecar does: only for triggers the scheduler has waiting beyond what
// it was granted, taking back the slots the scheduler returns. A slot a
// delivery used is not freed again.
func (s *Stream) Slots(actorType string, n uint32) {
	s.t.Helper()
	s.lock.Lock()
	sl := s.slotsOf(actorType)
	sl.free += n
	count := sl.grantable()
	s.lock.Unlock()
	if count > 0 {
		s.send(grant(actorType, count))
	}
}

// Demand returns the next pull demand the scheduler sent on the stream.
func (s *Stream) Demand() *schedulerv1pb.PullDemand {
	s.t.Helper()
	return s.WaitDemand(func(*schedulerv1pb.PullDemand) bool { return true })
}

// WaitDemand returns the first pull demand sent on the stream that matches
// fn, dropping the demands before it.
func (s *Stream) WaitDemand(fn func(*schedulerv1pb.PullDemand) bool) *schedulerv1pb.PullDemand {
	s.t.Helper()
	timeout := time.After(time.Second * 10)
	for {
		s.lock.Lock()
		for len(s.demands) > 0 {
			d := s.demands[0]
			s.demands = s.demands[1:]
			if fn(d) {
				s.lock.Unlock()
				return d
			}
		}
		s.lock.Unlock()
		select {
		case <-s.demanded:
		case <-timeout:
			require.Fail(s.t, "timed out waiting for a pull demand")
			return nil
		}
	}
}

func (s *Stream) Close() {
	s.cancel()
}

func (s *Stream) send(req *schedulerv1pb.WatchJobsRequest) {
	s.t.Helper()
	s.sendLock.Lock()
	defer s.sendLock.Unlock()
	require.NoError(s.t, s.stream.Send(req))
}

func (s *Stream) handleDemand(d *schedulerv1pb.PullDemand) {
	s.lock.Lock()
	s.demands = append(s.demands, d)
	select {
	case s.demanded <- struct{}{}:
	default:
	}
	sl := s.slotsOf(d.GetActorType())
	returned := min(d.GetReturned(), sl.granted)
	sl.granted -= returned
	sl.free += returned
	sl.demand = d
	count := sl.grantable()
	s.lock.Unlock()
	if count > 0 {
		// The stream is closing when this fails, and the test sees that.
		s.sendLock.Lock()
		_ = s.stream.Send(grant(d.GetActorType(), count))
		s.sendLock.Unlock()
	}
}

func (s *Stream) slotsOf(actorType string) *streamSlots {
	sl, ok := s.slots[actorType]
	if !ok {
		sl = new(streamSlots)
		s.slots[actorType] = sl
	}
	return sl
}

// delivered counts a granted delivery off the slots granted and off the last
// demand, as daprd does. The scheduler counts it off the same way and sends a
// new demand only when what waits differs from that count.
func (sl *streamSlots) delivered() {
	if w := sl.demand.GetWaiting(); w > 1 {
		sl.demand = &schedulerv1pb.PullDemand{ActorType: sl.demand.GetActorType(), Waiting: w - 1, Level: sl.demand.GetLevel()}
	} else {
		sl.demand = &schedulerv1pb.PullDemand{ActorType: sl.demand.GetActorType()}
	}
	if sl.granted > 0 {
		sl.granted--
	}
}

// grantable moves the free slots the last demand waits for onto granted, and
// returns how many.
func (sl *streamSlots) grantable() uint32 {
	waiting := sl.demand.GetWaiting()
	if waiting <= sl.granted {
		return 0
	}
	count := min(waiting-sl.granted, sl.free)
	sl.free -= count
	sl.granted += count
	return count
}

func grant(actorType string, count uint32) *schedulerv1pb.WatchJobsRequest {
	return &schedulerv1pb.WatchJobsRequest{WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_PullGrant{
		PullGrant: &schedulerv1pb.PullGrant{ActorType: actorType, Count: count},
	}}
}
