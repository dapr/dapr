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

package cluster

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	wfenginefake "github.com/dapr/dapr/pkg/runtime/wfengine/fake"
)

const testActivityType = "dapr.internal.default.myapp.activity"

// testStreamer returns a streamer whose stand-in for outgoing sends every
// message into resultCh until done is closed. sendOK says whether a send
// succeeds; a failed one closes the stream.
func testStreamer(p *Pull, addr string) *streamer {
	return testStreamerSending(p, addr, true)
}

func testStreamerSending(p *Pull, addr string, sendOK bool) *streamer {
	s := &streamer{
		addr:          addr,
		pull:          p,
		pullActorType: testActivityType,
		resultCh:      make(chan *schedulerv1pb.WatchJobsRequest, 16),
		pullCh:        make(chan pullSend),
		done:          make(chan struct{}),
		wfengine:      wfenginefake.New(),
	}
	go func() {
		for {
			select {
			case m := <-s.pullCh:
				if !sendOK {
					m.sent <- false
					close(s.done)
					return
				}
				s.resultCh <- m.req
				m.sent <- true
			case <-s.done:
				return
			}
		}
	}()
	return s
}

func actorTarget(id string) *schedulerv1pb.TargetActorReminder {
	return &schedulerv1pb.TargetActorReminder{Type: testActivityType, Id: id}
}

func wantRef(id string) *schedulerv1pb.ActorReminderRef {
	return &schedulerv1pb.ActorReminderRef{ActorType: testActivityType, ActorId: id, Name: "run-activity"}
}

func next(t *testing.T, s *streamer) *schedulerv1pb.WatchJobsRequest {
	t.Helper()
	select {
	case msg := <-s.resultCh:
		return msg
	case <-time.After(5 * time.Second):
		require.Fail(t, "no message sent")
		return nil
	}
}

// runBlocked starts a pull reminder on s that finishes with status when
// release is closed.
func runBlocked(p *Pull, s *streamer, id uint64, actorID string, status schedulerv1pb.WatchJobsRequestResultStatus) chan struct{} {
	release := make(chan struct{})
	p.run(s, id, actorTarget(actorID), "run-activity", func(context.Context) schedulerv1pb.WatchJobsRequestResultStatus {
		<-release
		return status
	})
	return release
}

func waitHeld(t *testing.T, p *Pull) {
	t.Helper()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		p.lock.Lock()
		defer p.lock.Unlock()
		for _, job := range p.jobs {
			assert.NotNil(c, job.status)
		}
	}, 5*time.Second, time.Millisecond)
}

func TestPull_ResultByIDOnTheDeliveringStream(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	s := testStreamer(p, "sched-0")
	p.attach(s)

	release := runBlocked(p, s, 7, "wf::1::0", schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
	assert.Equal(t, []*schedulerv1pb.ActorReminderRef{wantRef("wf::1::0")}, p.refs("sched-0"))
	assert.Empty(t, p.refs("sched-1"), "reminders are listed only to the scheduler that delivered them")

	close(release)
	got := next(t, s).GetResult()
	assert.Equal(t, uint64(7), got.GetId())
	assert.Nil(t, got.GetReminder())
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Empty(c, p.refs("sched-0"))
	}, 5*time.Second, time.Millisecond)
}

func TestPull_ResultByReferenceOnAnotherStream(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	delivering := testStreamer(p, "sched-0")
	other := testStreamer(p, "sched-0")
	elsewhere := testStreamer(p, "sched-1")
	p.attach(delivering)
	p.attach(other)
	p.attach(elsewhere)

	release := runBlocked(p, delivering, 7, "wf::1::0", schedulerv1pb.WatchJobsRequestResultStatus_FAILED)
	close(delivering.done)
	p.detach(delivering)

	close(release)
	got := next(t, other).GetResult()
	assert.Equal(t, uint64(0), got.GetId())
	assert.True(t, proto.Equal(wantRef("wf::1::0"), got.GetReminder()))
	assert.Equal(t, schedulerv1pb.WatchJobsRequestResultStatus_FAILED, got.GetStatus())
	assert.Empty(t, elsewhere.resultCh, "a result only goes to the scheduler that delivered it")
}

func TestPull_ResultHeldUntilAStreamConnects(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	delivering := testStreamer(p, "sched-0")
	p.attach(delivering)

	release := runBlocked(p, delivering, 7, "wf::1::0", schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
	close(delivering.done)
	p.detach(delivering)
	close(release)
	waitHeld(t, p)

	assert.Equal(t, []*schedulerv1pb.ActorReminderRef{wantRef("wf::1::0")}, p.refs("sched-0"),
		"a held result is listed so the scheduler keeps waiting for it")

	reconnected := testStreamer(p, "sched-0")
	p.attach(reconnected)
	require.True(t, p.flush(reconnected))
	got := next(t, reconnected).GetResult()
	assert.True(t, proto.Equal(wantRef("wf::1::0"), got.GetReminder()))
	assert.Equal(t, schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS, got.GetStatus())
	assert.Empty(t, p.refs("sched-0"))
}

func TestPull_RemindersOutliveTheirStream(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	s := testStreamer(p, "sched-0")
	p.attach(s)

	var ctxErr error
	var wg sync.WaitGroup
	wg.Add(1)
	release := make(chan struct{})
	p.run(s, 1, actorTarget("wf::1::0"), "run-activity", func(ctx context.Context) schedulerv1pb.WatchJobsRequestResultStatus {
		defer wg.Done()
		<-release
		ctxErr = ctx.Err()
		return schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS
	})

	close(s.done)
	p.detach(s)
	close(release)
	wg.Wait()
	require.NoError(t, ctxErr, "a closed stream does not cancel the reminder")
}

func TestConnector_InitialCarriesPullState(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	s := testStreamer(p, "sched-0")
	p.attach(s)
	release := runBlocked(p, s, 1, "wf::1::0", schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
	t.Cleanup(func() { close(release) })

	base := &schedulerv1pb.WatchJobsRequest{WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Initial{
		Initial: &schedulerv1pb.WatchJobsRequestInitial{AppId: "myapp"},
	}}
	c := &connector{
		req:           base,
		addr:          "sched-0",
		pull:          p,
		pullActorType: testActivityType,
	}

	req := c.initial()
	assert.Equal(t, "myapp", req.GetInitial().GetAppId())
	assert.Equal(t, []string{testActivityType}, req.GetInitial().GetPullActorTypes())
	require.Len(t, req.GetInitial().GetInflightReminders(), 1)
	assert.True(t, proto.Equal(wantRef("wf::1::0"), req.GetInitial().GetInflightReminders()[0]))
	assert.Empty(t, base.GetInitial().GetPullActorTypes(), "the shared request is not modified")

	c.pull = nil
	req = c.initial()
	assert.Same(t, base, req, "without pull dispatch the shared request is sent as is")
}

func TestPull_RetainDropsResultsOfDepartedSchedulers(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	s := testStreamer(p, "sched-0")
	p.attach(s)
	release := runBlocked(p, s, 1, "wf::1::0", schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
	close(s.done)
	p.detach(s)
	close(release)
	waitHeld(t, p)

	p.Retain([]string{"sched-0", "sched-1"})
	assert.Len(t, p.refs("sched-0"), 1)
	p.Retain([]string{"sched-1"})
	assert.Empty(t, p.refs("sched-0"))
}

func TestPull_FailedSendKeepsTheResult(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	s := testStreamerSending(p, "sched-0", false)
	p.attach(s)

	close(runBlocked(p, s, 1, "wf::1::0", schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS))
	waitHeld(t, p)
	assert.Equal(t, []*schedulerv1pb.ActorReminderRef{wantRef("wf::1::0")}, p.refs("sched-0"),
		"a result the stream failed to send is held and listed on reconnect")
}

func TestPull_FailedSendFreesTheStreamsGrants(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	sl := newSlots(2)
	s := testStreamerSending(p, "sched-0", false)
	s.wfengine = sl.engine()
	p.attach(s)
	require.True(t, sl.engine().ReserveActivitySlot())
	p.lock.Lock()
	s.granted = 1
	p.lock.Unlock()

	close(runBlocked(p, s, 1, "wf::1::0", schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS))
	waitHeld(t, p)
	assert.Zero(t, grantedOn(p, s))
	assert.Zero(t, sl.heldNow(), "the slot granted on a stream that failed a send is freed")
}

func TestPull_FlushSendsAHeldResultOnce(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	s := testStreamer(p, "sched-0")
	p.attach(s)
	release := runBlocked(p, s, 1, "wf::1::0", schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
	close(s.done)
	p.detach(s)
	close(release)
	waitHeld(t, p)

	// The sidecar's streams to the scheduler reconnect and flush together.
	// Their sends complete only once every flush has taken what it sends.
	streams := make([]*streamer, 3)
	for i := range streams {
		streams[i] = &streamer{
			addr:     "sched-0",
			pull:     p,
			resultCh: make(chan *schedulerv1pb.WatchJobsRequest, 16),
			pullCh:   make(chan pullSend),
			done:     make(chan struct{}),
		}
		t.Cleanup(func() { close(streams[i].done) })
	}
	var wg sync.WaitGroup
	for _, st := range streams {
		wg.Go(func() {
			assert.True(t, p.flush(st))
		})
	}
	time.Sleep(50 * time.Millisecond)
	for _, st := range streams {
		go func() {
			for {
				select {
				case m := <-st.pullCh:
					st.resultCh <- m.req
					m.sent <- true
				case <-st.done:
					return
				}
			}
		}()
	}
	wg.Wait()
	sent := 0
	for _, st := range streams {
		sent += len(st.resultCh)
	}
	assert.Equal(t, 1, sent, "a held result is sent once")
	assert.Empty(t, p.refs("sched-0"))
}

func TestPull_ResultForADepartedSchedulerIsDropped(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	p.Retain([]string{"sched-0"})
	s := testStreamer(p, "sched-0")
	p.attach(s)
	release := runBlocked(p, s, 1, "wf::1::0", schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
	close(s.done)
	p.detach(s)

	// The scheduler leaves the host list while the activity still runs.
	p.Retain([]string{"sched-1"})
	assert.Len(t, p.refs("sched-0"), 1, "a running reminder is still held")
	close(release)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Empty(c, p.refs("sched-0"), "its result is not held for a scheduler that left")
	}, 5*time.Second, time.Millisecond)
}

func TestPull_ShutdownReportsNothing(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	p := NewPull(ctx)
	s := testStreamer(p, "sched-0")
	p.attach(s)
	p.run(s, 1, actorTarget("wf::1::0"), "run-activity", func(ctx context.Context) schedulerv1pb.WatchJobsRequestResultStatus {
		<-ctx.Done()
		return schedulerv1pb.WatchJobsRequestResultStatus_FAILED
	})

	cancel()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Empty(c, p.refs("sched-0"))
	}, 5*time.Second, time.Millisecond)
	select {
	case msg := <-s.resultCh:
		require.Fail(t, "a reminder cut short by shutdown reports no result", "%v", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

// slots is a wfengine stand-in with an activity cap and a held slot count.
type slots struct {
	lock     sync.Mutex
	cap      uint32
	held     uint32
	reserves int
	changed  chan struct{}
}

func newSlots(capacity uint32) *slots {
	return &slots{cap: capacity, changed: make(chan struct{})}
}

func (sl *slots) notifyLocked() {
	close(sl.changed)
	sl.changed = make(chan struct{})
}

func (sl *slots) engine() *wfenginefake.Fake {
	return wfenginefake.New().
		WithActivityFreeSlots(func() (uint32, <-chan struct{}) {
			sl.lock.Lock()
			defer sl.lock.Unlock()
			return sl.cap - sl.held, sl.changed
		}).
		WithReserveActivitySlot(func() bool {
			sl.lock.Lock()
			defer sl.lock.Unlock()
			sl.reserves++
			if sl.held >= sl.cap {
				return false
			}
			sl.held++
			sl.notifyLocked()
			return true
		}).
		WithReleaseActivitySlot(func() {
			sl.lock.Lock()
			defer sl.lock.Unlock()
			sl.held--
			sl.notifyLocked()
		})
}

func (sl *slots) heldNow() uint32 {
	sl.lock.Lock()
	defer sl.lock.Unlock()
	return sl.held
}

func grantStreamer(p *Pull, addr string, sl *slots) *streamer {
	s := testStreamer(p, addr)
	s.wfengine = sl.engine()
	p.attach(s)
	return s
}

func runGrants(t *testing.T, p *Pull, sl *slots) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() { errCh <- p.grant(ctx, sl.engine(), testActivityType) }()
	t.Cleanup(func() {
		cancel()
		<-errCh
	})
}

func demandOf(waiting uint32, level schedulerv1pb.PriorityLevel, returned uint32) *schedulerv1pb.PullDemand {
	return &schedulerv1pb.PullDemand{ActorType: testActivityType, Waiting: waiting, Level: level, Returned: returned}
}

func nextGrant(t *testing.T, s *streamer) *schedulerv1pb.PullGrant {
	t.Helper()
	g := next(t, s).GetPullGrant()
	require.NotNil(t, g)
	assert.Equal(t, testActivityType, g.GetActorType())
	assert.Equal(t, uint32(1), g.GetCount())
	return g
}

func assertNoMessage(t *testing.T, s *streamer) {
	t.Helper()
	select {
	case msg := <-s.resultCh:
		require.Fail(t, "unexpected message", "%v", msg)
	case <-time.After(100 * time.Millisecond):
	}
}

func grantedOn(p *Pull, s *streamer) uint32 {
	p.lock.Lock()
	defer p.lock.Unlock()
	return s.granted
}

func TestPull_GrantsTheHighestLevelFirst(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	sl := newSlots(1)
	low := grantStreamer(p, "sched-0", sl)
	critical := grantStreamer(p, "sched-1", sl)
	p.demand(low, demandOf(1, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_LOW, 0))
	p.demand(critical, demandOf(1, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_CRITICAL, 0))
	runGrants(t, p, sl)

	nextGrant(t, critical)
	assertNoMessage(t, low)
	assert.Equal(t, uint32(1), sl.heldNow())

	// The critical scheduler hands its slot back: it goes to the other one.
	for range p.demand(critical, demandOf(0, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED, 1)) {
		sl.engine().ReleaseActivitySlot()
	}
	nextGrant(t, low)
	assert.Equal(t, uint32(1), sl.heldNow())
	assert.Equal(t, uint32(0), grantedOn(p, critical))
	assert.Equal(t, uint32(1), grantedOn(p, low))
}

func TestPull_GrantsUpToWhatIsWaiting(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	sl := newSlots(5)
	s := grantStreamer(p, "sched-0", sl)
	p.demand(s, demandOf(2, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL, 0))
	runGrants(t, p, sl)

	nextGrant(t, s)
	nextGrant(t, s)
	assertNoMessage(t, s)
	assert.Equal(t, uint32(2), sl.heldNow())
}

func TestPull_RotatesBetweenSchedulersAtOneLevel(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	sl := newSlots(4)
	a := grantStreamer(p, "sched-0", sl)
	b := grantStreamer(p, "sched-1", sl)
	p.demand(a, demandOf(10, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_HIGH, 0))
	p.demand(b, demandOf(10, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_HIGH, 0))
	runGrants(t, p, sl)

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, uint32(4), sl.heldNow())
	}, 5*time.Second, time.Millisecond)
	assert.Equal(t, uint32(2), grantedOn(p, a))
	assert.Equal(t, uint32(2), grantedOn(p, b))
}

func TestPull_RotatesInTurnWhateverWakesItBetweenGrants(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	sl := newSlots(1)
	a := grantStreamer(p, "sched-0", sl)
	b := grantStreamer(p, "sched-1", sl)
	waiting := map[*streamer]uint32{a: 10, b: 10}
	for s, w := range waiting {
		p.demand(s, demandOf(w, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL, 0))
	}
	runGrants(t, p, sl)

	var last string
	for i := range 6 {
		var got *streamer
		select {
		case msg := <-a.resultCh:
			require.NotNil(t, msg.GetPullGrant())
			got = a
		case msg := <-b.resultCh:
			require.NotNil(t, msg.GetPullGrant())
			got = b
		case <-time.After(5 * time.Second):
			require.Fail(t, "no grant sent")
		}
		assert.NotEqual(t, last, got.addr, "grant %d goes to the other scheduler", i)
		last = got.addr

		// The grant is delivered, its scheduler says it waits for one less,
		// and the other repeats its demand: wakes that grant nothing.
		slot := p.delivered(got, true)
		require.NotNil(t, slot)
		require.True(t, slot.take())
		waiting[got]--
		for range i + 1 {
			for s, w := range waiting {
				p.demand(s, demandOf(w, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL, 0))
			}
		}
		assertNoMessage(t, a)
		assertNoMessage(t, b)
		sl.engine().ReleaseActivitySlot()
	}
}

func TestPull_GrantedDeliveryCountsOffWhatWaits(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	sl := newSlots(2)
	a := grantStreamer(p, "sched-0", sl)
	b := grantStreamer(p, "sched-1", sl)
	p.demand(a, demandOf(1, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL, 0))
	runGrants(t, p, sl)
	nextGrant(t, a)

	// The grant is delivered: the one trigger that waited on sched-0 is gone,
	// though its next demand has not come yet. A wake from the other
	// scheduler grants it nothing more, while a slot is free.
	slot := p.delivered(a, true)
	require.NotNil(t, slot)
	require.True(t, slot.take())
	p.demand(b, demandOf(0, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED, 0))
	assertNoMessage(t, a)
	assertNoMessage(t, b)
	assert.Equal(t, uint32(1), sl.heldNow())

	// Its next demand says one more waits: that is granted.
	p.demand(a, demandOf(1, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL, 0))
	nextGrant(t, a)
}

func TestPull_GrantsOnlyOnTheFirstStreamToAScheduler(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	sl := newSlots(2)
	first := grantStreamer(p, "sched-0", sl)
	second := grantStreamer(p, "sched-0", sl)
	p.demand(second, demandOf(2, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL, 0))
	runGrants(t, p, sl)
	assertNoMessage(t, first)

	p.demand(first, demandOf(1, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL, 0))
	nextGrant(t, first)
	assertNoMessage(t, second)

	// The first stream leaves and its grant is freed.
	assert.Equal(t, uint32(1), p.detach(first))
	sl.engine().ReleaseActivitySlot()
	nextGrant(t, second)
	nextGrant(t, second)
}

func TestPull_IdleWithNothingWaiting(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	sl := newSlots(3)
	s := grantStreamer(p, "sched-0", sl)
	runGrants(t, p, sl)
	assertNoMessage(t, s)
	sl.lock.Lock()
	defer sl.lock.Unlock()
	assert.Zero(t, sl.reserves, "no slot is reserved while nothing waits")
}

func TestPull_DeliveredMovesAGrantOntoTheDelivery(t *testing.T) {
	t.Parallel()
	p := NewPull(t.Context())
	sl := newSlots(2)
	s := grantStreamer(p, "sched-0", sl)
	p.demand(s, demandOf(2, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL, 0))
	runGrants(t, p, sl)
	nextGrant(t, s)
	nextGrant(t, s)
	p.demand(s, demandOf(0, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED, 0))

	assert.Nil(t, p.delivered(s, false), "a delivery without a grant holds no slot")
	assert.Equal(t, uint32(2), grantedOn(p, s))

	taken := p.delivered(s, true)
	require.NotNil(t, taken)
	freed := p.delivered(s, true)
	require.NotNil(t, freed)
	assert.Equal(t, uint32(0), grantedOn(p, s))

	// The activity took one slot over: it stays held. The other is freed.
	assert.True(t, taken.take())
	taken.free()
	freed.free()
	freed.free()
	assert.Equal(t, uint32(1), sl.heldNow())
}
