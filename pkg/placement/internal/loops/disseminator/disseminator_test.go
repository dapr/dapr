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
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/placement/internal/loops"
	"github.com/dapr/dapr/pkg/placement/internal/loops/disseminator/store"
	"github.com/dapr/dapr/pkg/placement/internal/loops/disseminator/timeout"
	v1pb "github.com/dapr/dapr/pkg/proto/placement/v1"
	"github.com/dapr/kit/events/loop/fake"
)

func newTestDisseminator(t *testing.T) *disseminator {
	t.Helper()

	dissLoop := fake.New[loops.EventDisseminator]()

	d := &disseminator{
		nsLoop:           fake.New[loops.EventNamespace](),
		loop:             dissLoop,
		timeout:          5 * time.Second,
		namespace:        "default",
		streams:          make(map[uint64]*streamConn),
		store:            store.New(store.Options{ReplicationFactor: 1}),
		currentOperation: v1pb.HostOperation_REPORT,
		timeoutQ: timeout.New(timeout.Options{
			Loop:    dissLoop,
			Timeout: 5 * time.Second,
		}),
	}

	t.Cleanup(func() { d.timeoutQ.Close() })

	return d
}

type fakeStreamLoop struct {
	loop     *fake.Fake[loops.EventStream]
	enqueued atomic.Int32
	closeCh  chan struct{}
}

func addFakeStream(d *disseminator, idx uint64, entities []string) *fakeStreamLoop {
	fs := &fakeStreamLoop{closeCh: make(chan struct{}, 1)}
	fs.loop = fake.New[loops.EventStream]().
		WithEnqueue(func(loops.EventStream) { fs.enqueued.Add(1) }).
		WithClose(func(loops.EventStream) {
			select {
			case fs.closeCh <- struct{}{}:
			default:
			}
		})

	d.streams[idx] = &streamConn{
		loop:         fs.loop,
		currentState: v1pb.HostOperation_REPORT,
		hasActors:    len(entities) > 0,
	}
	if len(entities) > 0 {
		//nolint:gosec
		d.store.Set(idx, &v1pb.Host{
			Name:      "app-" + string(rune('0'+idx)),
			Id:        "app-" + string(rune('0'+idx)),
			Namespace: "default",
			Entities:  entities,
		})
	}
	d.connCount.Add(1)
	if len(entities) > 0 {
		d.actorConnCount.Add(1)
	}
	if idx >= d.streamIDx {
		d.streamIDx = idx + 1
	}
	return fs
}

func host(id string, entities ...string) *v1pb.Host {
	return &v1pb.Host{
		Name:      id,
		Id:        id,
		Namespace: "default",
		Entities:  entities,
	}
}

func TestHandleTimeout_IgnoresStaleVersion(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 5

	d.handleTimeout(t.Context(), &loops.DisseminationTimeout{Version: 3})

	assert.Len(t, d.streams, 1)
	assert.True(t, d.store.Has(0))
}

func TestHandleTimeout_ClosesOnlyNonRespondingStreams(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	addFakeStream(d, 1, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_LOCK
	d.streams[0].currentState = v1pb.HostOperation_LOCK
	d.streams[1].currentState = v1pb.HostOperation_REPORT

	d.handleTimeout(t.Context(), &loops.DisseminationTimeout{Version: 1})

	assert.Contains(t, d.streams, uint64(0))
	assert.NotContains(t, d.streams, uint64(1))
	assert.False(t, d.store.Has(1))
	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
	assert.Equal(t, uint64(2), d.currentVersion)
}

func TestHandleTimeout_AllStreamsRemoved_NoStreamsLeft(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_LOCK
	d.streams[0].currentState = v1pb.HostOperation_REPORT

	d.handleTimeout(t.Context(), &loops.DisseminationTimeout{Version: 1})

	assert.Empty(t, d.streams)
	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

func TestHandleTimeout_WaitingConnectionsSurvive(t *testing.T) {
	t.Skip("requires real gRPC stream for addStream — covered by integration test waitingcancel")
}

func TestHandleTimeout_ProcessesWaitingDeletes(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	addFakeStream(d, 1, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_LOCK
	d.streams[0].currentState = v1pb.HostOperation_LOCK
	d.streams[1].currentState = v1pb.HostOperation_REPORT
	d.waitingToDelete = []uint64{99}
	d.store.Set(99, host("departed", "actorA"))

	d.handleTimeout(t.Context(), &loops.DisseminationTimeout{Version: 1})

	assert.False(t, d.store.Has(99))
	assert.Nil(t, d.waitingToDelete)
}

func TestHandleCloseStream_RemovesFromStreams(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})

	d.handleCloseStream(t.Context(), &loops.ConnCloseStream{StreamIDx: 0, Namespace: "default"})

	assert.NotContains(t, d.streams, uint64(0))
	assert.Equal(t, int64(0), d.connCount.Load())
}

func TestHandleCloseStream_QueuesDeleteDuringRound(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	addFakeStream(d, 1, []string{"actorA"})
	d.currentOperation = v1pb.HostOperation_LOCK

	d.handleCloseStream(t.Context(), &loops.ConnCloseStream{StreamIDx: 0, Namespace: "default"})

	assert.NotContains(t, d.streams, uint64(0))
	assert.Contains(t, d.waitingToDelete, uint64(0))
	assert.True(t, d.store.Has(0))
}

func TestHandleCloseStream_ProcessesImmediatelyInReportState(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	addFakeStream(d, 1, []string{"actorA"})
	d.currentOperation = v1pb.HostOperation_REPORT

	d.handleCloseStream(t.Context(), &loops.ConnCloseStream{StreamIDx: 0, Namespace: "default"})

	assert.False(t, d.store.Has(0))
	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
}

func TestHandleCloseStream_DecrementsTargetState(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	addFakeStream(d, 1, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_LOCK
	d.streamsInTargetState = 1
	d.streams[0].currentState = v1pb.HostOperation_LOCK

	d.handleCloseStream(t.Context(), &loops.ConnCloseStream{StreamIDx: 0, Namespace: "default"})

	assert.Equal(t, 0, d.streamsInTargetState)
}

func TestHandleCloseStream_AdvancesPhaseWhenLastNonResponder(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	addFakeStream(d, 1, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_LOCK
	d.streamsInTargetState = 1
	d.streams[0].currentState = v1pb.HostOperation_LOCK
	d.streams[1].currentState = v1pb.HostOperation_REPORT

	d.handleCloseStream(t.Context(), &loops.ConnCloseStream{StreamIDx: 1, Namespace: "default"})

	assert.Equal(t, v1pb.HostOperation_UPDATE, d.currentOperation)
}

func TestHandleCloseStream_NoActorsSkipsDissemination(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, nil)
	addFakeStream(d, 1, []string{"actorA"})

	d.handleCloseStream(t.Context(), &loops.ConnCloseStream{StreamIDx: 0, Namespace: "default"})

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

func TestHandleCloseStream_IgnoresUnknownStream(t *testing.T) {
	d := newTestDisseminator(t)
	d.handleCloseStream(t.Context(), &loops.ConnCloseStream{StreamIDx: 999, Namespace: "default"})
}

func TestAdvancePhase_LockToUpdate(t *testing.T) {
	d := newTestDisseminator(t)
	fakeLoop := addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_LOCK
	d.streamsInTargetState = 1

	d.advancePhase(t.Context())

	assert.Equal(t, v1pb.HostOperation_UPDATE, d.currentOperation)
	assert.Equal(t, 0, d.streamsInTargetState)
	assert.Equal(t, int32(1), fakeLoop.enqueued.Load())
}

func TestAdvancePhase_UpdateToUnlock(t *testing.T) {
	d := newTestDisseminator(t)
	fakeLoop := addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_UPDATE
	d.streamsInTargetState = 1

	d.advancePhase(t.Context())

	assert.Equal(t, v1pb.HostOperation_UNLOCK, d.currentOperation)
	assert.Equal(t, 0, d.streamsInTargetState)
	assert.Equal(t, int32(1), fakeLoop.enqueued.Load())
}

func TestAdvancePhase_UnlockToReport(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_UNLOCK
	d.streamsInTargetState = 1

	d.advancePhase(t.Context())

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

func TestAdvancePhase_UnlockProcessesWaitingDeletes(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_UNLOCK
	d.streamsInTargetState = 1
	d.waitingToDelete = []uint64{99}
	d.store.Set(99, host("gone", "actorA"))

	d.advancePhase(t.Context())

	assert.False(t, d.store.Has(99))
	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
}

func TestAdvancePhase_NoAdvanceIfNotAllResponded(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	addFakeStream(d, 1, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_LOCK
	d.streamsInTargetState = 1

	d.advancePhase(t.Context())

	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
}

func TestHandleAdd_QueuesDuringActiveRound(t *testing.T) {
	d := newTestDisseminator(t)
	d.currentOperation = v1pb.HostOperation_LOCK

	d.handleAdd(t.Context(), &loops.ConnAdd{
		InitialHost: host("queued-app", "actorA"),
		Cancel:      func(error) {},
	})

	assert.Len(t, d.waitingToDisseminate, 1)
	assert.Empty(t, d.streams)
}

func TestHandleAdd_ProcessesPendingDeletesFirst(t *testing.T) {
	t.Skip("requires real gRPC stream for addStream — covered by integration tests")
}

func TestProcessWaitingDeletes_DeletesFromStoreAndStartsRound(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.store.Set(99, host("old", "actorA"))
	d.waitingToDelete = []uint64{99}

	d.processWaitingDeletes()

	assert.False(t, d.store.Has(99))
	assert.Nil(t, d.waitingToDelete)
	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
}

func TestProcessWaitingDeletes_NoopIfEmpty(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})

	d.processWaitingDeletes()

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

func TestProcessWaitingDeletes_NoopIfNoStreams(t *testing.T) {
	d := newTestDisseminator(t)
	d.store.Set(99, host("old", "actorA"))
	d.waitingToDelete = []uint64{99}

	d.processWaitingDeletes()

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

func TestProcessWaitingDisseminate_EmptyQueue_Noop(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})

	d.processWaitingDisseminate(t.Context(), false)

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
	assert.Equal(t, uint64(0), d.currentVersion)
}

func TestProcessWaitingDisseminate_EmptyQueue_ForceRoundIgnored(t *testing.T) {
	// forceRound only forces a follow-up round when there is queued work to
	// drain. With nothing queued, the caller is responsible for not calling
	// us at all.
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})

	d.processWaitingDisseminate(t.Context(), true)

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

func TestProcessWaitingDisseminate_AddStreamPaths(t *testing.T) {
	t.Skip("paths that hit addStream require a real gRPC stream — covered by integration test coalesce")
}

func TestHandleCoalesceFire_EmptyQueues_ClearsTimer(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.coalesceWindow = time.Hour
	timer := time.AfterFunc(time.Hour, func() {})
	t.Cleanup(func() { timer.Stop() })
	d.coalesceTimer = timer

	d.handleCoalesceFire(t.Context())

	assert.Nil(t, d.coalesceTimer)
	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

func TestHandleCoalesceFire_DeletesOnly_StartsRound(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.store.Set(99, host("departed", "actorA"))
	d.waitingToDelete = []uint64{99}
	d.coalesceWindow = time.Hour
	timer := time.AfterFunc(time.Hour, func() {})
	t.Cleanup(func() { timer.Stop() })
	d.coalesceTimer = timer

	d.handleCoalesceFire(t.Context())

	assert.Nil(t, d.coalesceTimer)
	assert.False(t, d.store.Has(99))
	assert.Nil(t, d.waitingToDelete)
	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
}

func TestHandleCoalesceFire_DeletesPlusAdds_AddPathRequiresStream(t *testing.T) {
	t.Skip("paths that drain waitingToDisseminate require a real gRPC stream — covered by integration test coalesce")
}

func TestAdvancePhase_UnlockArmsCoalesceTimer(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_UNLOCK
	d.streamsInTargetState = 1
	d.coalesceWindow = time.Hour
	d.waitingToDelete = []uint64{99}
	d.store.Set(99, host("queued", "actorA"))

	d.advancePhase(t.Context())
	t.Cleanup(func() {
		if d.coalesceTimer != nil {
			d.coalesceTimer.Stop()
		}
	})

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
	assert.NotNil(t, d.coalesceTimer, "coalesce timer should be armed when queues are non-empty")
	// Deletes stay queued until the timer fires.
	assert.True(t, d.store.Has(99))
	assert.Equal(t, []uint64{99}, d.waitingToDelete)
}

func TestAdvancePhase_UnlockNoCoalesceWindow_DrainsDeletes(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_UNLOCK
	d.streamsInTargetState = 1
	d.waitingToDelete = []uint64{99}
	d.store.Set(99, host("departed", "actorA"))

	d.advancePhase(t.Context())

	assert.Nil(t, d.coalesceTimer)
	assert.False(t, d.store.Has(99))
	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
}

func TestReportedLock_AdvancesToUpdate(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_LOCK

	d.handleReportedLock(0)

	assert.Equal(t, v1pb.HostOperation_UPDATE, d.currentOperation)
	assert.Equal(t, 0, d.streamsInTargetState)
}

func TestReportedLock_WaitsForAllStreams(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	addFakeStream(d, 1, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_LOCK

	d.handleReportedLock(0)

	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
	assert.Equal(t, 1, d.streamsInTargetState)
}

func TestReportedUpdate_AdvancesToUnlock(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_UPDATE

	d.handleReportedUpdate(0)

	assert.Equal(t, v1pb.HostOperation_UNLOCK, d.currentOperation)
}

func TestReportedUnlock_CompletesRound(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_UNLOCK

	d.handleReportedUnlock(t.Context(), 0)

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

func TestReportedUnlock_ProcessesWaitingDeletes(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_UNLOCK
	d.waitingToDelete = []uint64{99}
	d.store.Set(99, host("departed", "actorA"))

	d.handleReportedUnlock(t.Context(), 0)

	assert.False(t, d.store.Has(99))
	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
}

func TestReportedUnlock_CollectsOrphans(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})
	d.currentVersion = 1
	d.currentOperation = v1pb.HostOperation_UNLOCK
	d.store.Set(99, host("orphan", "actorA"))

	d.handleReportedUnlock(t.Context(), 0)

	assert.False(t, d.store.Has(99))
	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
}

func TestDoReport_NoStoreChange_NoRound(t *testing.T) {
	d := newTestDisseminator(t)
	addFakeStream(d, 0, []string{"actorA"})

	d.doReport(0, host("app-0", "actorA"))

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

func TestDoReport_StoreChange_StartsLockRound(t *testing.T) {
	d := newTestDisseminator(t)
	fakeLoop := addFakeStream(d, 0, []string{"actorA"})

	d.doReport(0, host("app-0", "actorA", "actorB"))

	assert.Equal(t, v1pb.HostOperation_LOCK, d.currentOperation)
	assert.Equal(t, uint64(1), d.currentVersion)
	assert.Equal(t, int32(1), fakeLoop.enqueued.Load())
}

func TestReportedHost_IgnoresAcksForOtherPhase(t *testing.T) {
	tests := map[string]struct {
		current v1pb.HostOperation
		ack     v1pb.HostOperation
	}{
		"lock ack during report":   {current: v1pb.HostOperation_REPORT, ack: v1pb.HostOperation_LOCK},
		"update ack during report": {current: v1pb.HostOperation_REPORT, ack: v1pb.HostOperation_UPDATE},
		"unlock ack during report": {current: v1pb.HostOperation_REPORT, ack: v1pb.HostOperation_UNLOCK},
		"update ack during lock":   {current: v1pb.HostOperation_LOCK, ack: v1pb.HostOperation_UPDATE},
		"unlock ack during update": {current: v1pb.HostOperation_UPDATE, ack: v1pb.HostOperation_UNLOCK},
		"lock ack during unlock":   {current: v1pb.HostOperation_UNLOCK, ack: v1pb.HostOperation_LOCK},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			d := newTestDisseminator(t)
			fakeLoop := addFakeStream(d, 0, []string{"actorA"})
			d.currentVersion = 1
			d.currentOperation = test.current

			version := uint64(1)
			d.handleReportedHost(t.Context(), &loops.ReportedHost{
				StreamIDx: 0,
				Host:      &v1pb.Host{Id: "app-0", Namespace: "default", Operation: test.ack, Version: &version},
			})

			assert.Equal(t, test.current, d.currentOperation)
			assert.Equal(t, 0, d.streamsInTargetState)
			assert.Equal(t, v1pb.HostOperation_REPORT, d.streams[0].currentState)
			assert.Equal(t, int32(0), fakeLoop.enqueued.Load())
		})
	}
}

// A daprd which declares actor types but has no actor state store reports its
// (empty) host twice on the same stream, so it gets the one-shot table twice.
// The acks of the second push must not complete a namespace-wide round and
// send an UNLOCK that the other streams ignore, leaving the disseminator
// stuck outside REPORT with no timeout armed.
func TestReportedHost_RepeatedTablePushDoesNotStartRound(t *testing.T) {
	d := newTestDisseminator(t)
	actorHost := addFakeStream(d, 0, []string{"actorA"})
	addFakeStream(d, 1, nil)
	d.currentVersion = 17

	report := func(op v1pb.HostOperation) {
		var version *uint64
		if op != v1pb.HostOperation_REPORT {
			v := d.currentVersion
			version = &v
		}
		d.handleReportedHost(t.Context(), &loops.ReportedHost{
			StreamIDx: 1,
			Host:      &v1pb.Host{Id: "no-state-store", Namespace: "default", Operation: op, Version: version},
		})
	}

	report(v1pb.HostOperation_REPORT)
	report(v1pb.HostOperation_REPORT)
	for range 2 {
		report(v1pb.HostOperation_LOCK)
		report(v1pb.HostOperation_UPDATE)
		report(v1pb.HostOperation_UNLOCK)
	}

	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
	assert.Equal(t, uint64(17), d.currentVersion)
	assert.Equal(t, 0, d.streamsInTargetState)
	assert.Equal(t, int32(0), actorHost.enqueued.Load())
}

func TestStoreCollectOrphans(t *testing.T) {
	s := store.New(store.Options{ReplicationFactor: 1})
	s.Set(0, host("alive", "actorA"))
	s.Set(1, host("orphan", "actorA"))
	s.Set(2, host("also-alive", "actorA"))

	activeStreams := map[uint64]bool{0: true, 2: true}

	var orphans []uint64
	s.CollectOrphans(func(idx uint64) bool {
		return activeStreams[idx]
	}, &orphans)

	assert.ElementsMatch(t, []uint64{uint64(1)}, orphans)
}

func TestStoreCollectOrphans_NoOrphans(t *testing.T) {
	s := store.New(store.Options{ReplicationFactor: 1})
	s.Set(0, host("alive", "actorA"))

	activeStreams := map[uint64]bool{0: true}

	var orphans []uint64
	s.CollectOrphans(func(idx uint64) bool {
		return activeStreams[idx]
	}, &orphans)

	assert.Empty(t, orphans)
}

// Once the loop is being closed, what is queued ahead of the Shutdown must
// not be worked through: a backlog of reports from a host without actor types
// otherwise costs a table push each before placement can exit.
func TestHandle_Closing_DropsQueuedEvents(t *testing.T) {
	d := newTestDisseminator(t)
	d.closing = new(atomic.Bool)
	withActors := addFakeStream(d, 0, []string{"actorA"})
	noActors := addFakeStream(d, 1, nil)

	report := &loops.ReportedHost{
		StreamIDx: 1,
		Host: &v1pb.Host{
			Id: "noactors", Namespace: "default",
			Operation: v1pb.HostOperation_REPORT,
		},
	}

	require.NoError(t, d.Handle(t.Context(), report))
	assert.Equal(t, int32(1), noActors.enqueued.Load(), "a report is answered with a table push while running")

	d.closing.Store(true)

	for range 1000 {
		require.NoError(t, d.Handle(t.Context(), report))
	}
	require.NoError(t, d.Handle(t.Context(), &loops.ConnCloseStream{StreamIDx: 0}))
	require.NoError(t, d.Handle(t.Context(), &loops.DisseminationTimeout{Version: d.currentVersion}))
	require.NoError(t, d.Handle(t.Context(), &loops.CoalesceFire{}))

	assert.Equal(t, int32(1), noActors.enqueued.Load(), "no table push once closing")
	assert.Equal(t, int32(0), withActors.enqueued.Load())
	assert.Len(t, d.streams, 2, "streams are left for the Shutdown to close")
	assert.Empty(t, withActors.closeCh)
	assert.Equal(t, v1pb.HostOperation_REPORT, d.currentOperation)
}

// A connection which is still queued when the loop is closed has an RPC
// waiting for its cancel.
func TestHandle_Closing_CancelsQueuedConnAdd(t *testing.T) {
	d := newTestDisseminator(t)
	d.closing = new(atomic.Bool)
	d.closing.Store(true)

	ctx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(nil) })

	require.NoError(t, d.Handle(t.Context(), &loops.ConnAdd{
		InitialHost: host("queued", "actorA"),
		Cancel:      cancel,
	}))
	assert.Empty(t, d.streams)
	require.NoError(t, ctx.Err())

	errShutdown := errors.New("shutting down")
	require.NoError(t, d.Handle(t.Context(), &loops.Shutdown{Error: errShutdown}))
	assert.ErrorIs(t, context.Cause(ctx), errShutdown)
}

// A callback which has already fired must not enqueue its event once the
// timer has been stopped through the production path.
func TestCoalesceTimerStopDropsLateFire(t *testing.T) {
	var enqueued atomic.Int32
	events := make(chan loops.EventDisseminator, 2)

	d := newTestDisseminator(t)
	d.loop = fake.New[loops.EventDisseminator]().WithEnqueue(func(e loops.EventDisseminator) {
		enqueued.Add(1)
		events <- e
	})
	// Long window: the callback is driven by the test, not by the timer.
	d.coalesceWindow = time.Hour
	d.startCoalesceTimer()

	state := d.coalesceState
	require.NotNil(t, state)

	state.fire()
	require.Equal(t, int32(1), enqueued.Load(), "a fire before stop must enqueue")
	require.IsType(t, &loops.CoalesceFire{}, <-events)

	d.stopCoalesceTimer()

	state.fire()
	assert.Equal(t, int32(1), enqueued.Load(), "a fire after stop must be dropped")
	assert.Nil(t, d.coalesceTimer)
	assert.Nil(t, d.coalesceState)
}

// stopCoalesceTimer must not return while a callback which has already fired
// is still enqueueing: the caller may hand the disseminator to another
// namespace as soon as it returns.
func TestStopCoalesceTimerWaitsForInFlightCallback(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enqueued atomic.Int32

	d := newTestDisseminator(t)
	d.loop = fake.New[loops.EventDisseminator]().WithEnqueue(func(loops.EventDisseminator) {
		enqueued.Add(1)
		close(entered)
		<-release
	})
	d.coalesceWindow = time.Microsecond
	d.startCoalesceTimer()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("coalesce timer callback did not fire")
	}

	stopped := make(chan struct{})
	go func() {
		d.stopCoalesceTimer()
		close(stopped)
	}()

	select {
	case <-stopped:
		close(release)
		t.Fatal("stopCoalesceTimer returned while the callback was still enqueueing")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stopCoalesceTimer did not return after the callback finished")
	}

	assert.Equal(t, int32(1), enqueued.Load())
	assert.Nil(t, d.coalesceTimer)
	assert.Nil(t, d.coalesceState)
}

// The coalesce timer can fire just as the last stream in a namespace closes.
// Shutdown must wait for a callback which is still running, and the callback
// must not enqueue anything once it has returned: the disseminator goes back
// to the pool and another namespace can take it and reset its loop.
func TestCoalesceCallbackDoesNotOutliveShutdown(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enqueued atomic.Int32

	var enteredOnce sync.Once

	d := newTestDisseminator(t)
	d.loop = fake.New[loops.EventDisseminator]().WithEnqueue(func(loops.EventDisseminator) {
		enqueued.Add(1)
		enteredOnce.Do(func() { close(entered) })
		<-release
	})
	d.coalesceWindow = time.Microsecond
	d.startCoalesceTimer()

	state := d.coalesceState
	require.NotNil(t, state)

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("coalesce timer callback did not fire")
	}

	shutdownDone := make(chan struct{})
	go func() {
		d.handleShutdown(&loops.Shutdown{})
		close(shutdownDone)
	}()

	// The disseminator must not be returned to the pool while the callback
	// still holds its reference to the old loop.
	select {
	case <-shutdownDone:
		close(release)
		t.Fatal("handleShutdown returned while the coalesce callback was still running")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handleShutdown did not finish after the callback returned")
	}

	// Another namespace reclaims the pooled disseminator. A callback holding
	// the old state must not enqueue anything after that.
	before := enqueued.Load()
	New(Options{
		NamespaceLoop:               fake.New[loops.EventNamespace](),
		Namespace:                   "other",
		ReplicationFactor:           1,
		DisseminationTimeout:        time.Second,
		DisseminationCoalesceWindow: time.Second,
	})
	state.fire()
	assert.Equal(t, before, enqueued.Load(), "a stale coalesce callback enqueued after shutdown")
}

// A table request which is still queued when the loop is closed has a
// requester waiting for its answer.
func TestHandle_Closing_AnswersTableRequest(t *testing.T) {
	d := newTestDisseminator(t)
	d.closing = new(atomic.Bool)
	d.closing.Store(true)
	addFakeStream(d, 0, []string{"actorA"})

	var got *v1pb.StatePlacementTable
	require.NoError(t, d.Handle(t.Context(), &loops.NamespaceTableRequest{
		Table: func(table *v1pb.StatePlacementTable) { got = table },
	}))
	if assert.NotNil(t, got) {
		assert.Len(t, got.GetHosts(), 1)
	}
}
