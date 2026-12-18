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

package executor

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/dapr/dapr/pkg/actors/targets"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

func keptReq(data []byte) *internalsv1pb.InternalInvokeRequest {
	req := completeReq(TaskTypeWorkflow, data)
	req.Metadata[MetadataKeep] = &internalsv1pb.ListStringValue{Values: []string{strconv.FormatBool(true)}}
	return req
}

// reportKept sends a kept completion to a in the background and returns its
// call's answer.
func reportKept(ctx context.Context, a targets.Interface, data []byte) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := a.InvokeMethod(ctx, keptReq(data))
		done <- err
	}()
	return done
}

// reportKeptID is reportKept for a completion its caller stamped with the
// delivery ID id.
func reportKeptID(ctx context.Context, a targets.Interface, data []byte, id string) <-chan error {
	req := keptReq(data)
	req.Metadata[MetadataDelivery] = &internalsv1pb.ListStringValue{Values: []string{id}}
	done := make(chan error, 1)
	go func() {
		_, err := a.InvokeMethod(ctx, req)
		done <- err
	}()
	return done
}

func requireUnanswered(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		require.Failf(t, "the kept completion's call was answered before a waiter took it", "err=%v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func requireAnswered(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		require.Fail(t, "the kept completion's call was not answered")
		return nil
	}
}

func awaitParked(t *testing.T, f *factory, key string) {
	t.Helper()
	require.Eventually(t, func() bool { return parkedOn(f, key) }, 5*time.Second, 5*time.Millisecond)
}

func Test_keptCompletionAnsweredOnceClaimed(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	done := reportKept(t.Context(), f.GetOrCreate("abc"), []byte("r"))
	awaitParked(t, f, "abc")
	requireUnanswered(t, done)

	res, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	require.Equal(t, int32(codes.OK), res.GetStatus().GetCode())
	assert.Equal(t, []byte("r"), res.GetMessage().GetData().GetValue())
	require.NoError(t, requireAnswered(t, done))
}

func Test_keptCompletionAnsweredOnceAcked(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	done := reportKept(t.Context(), f.GetOrCreate("abc"), []byte("r"))
	awaitParked(t, f, "abc")

	s := watchServed(t, f.GetOrCreate("abc"), true, nil)
	assert.Equal(t, []byte("r"), s.data)
	requireUnanswered(t, done)

	_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), ackReq(s.id))
	require.NoError(t, err)
	require.NoError(t, requireAnswered(t, done))
}

func Test_keptCompletionAnsweredOnceSentWithoutAcks(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	done := reportKept(t.Context(), f.GetOrCreate("abc"), []byte("r"))
	awaitParked(t, f, "abc")

	s := watchServed(t, f.GetOrCreate("abc"), false, nil)
	assert.Equal(t, []byte("r"), s.data)
	require.NoError(t, requireAnswered(t, done))
}

// Test_keptCompletionStaysAfterFailedSend: the stream to the watcher breaks
// after the send. The completion is not taken: the watcher's next stream is
// served it, and the call is answered once that one acknowledges it.
func Test_keptCompletionStaysAfterFailedSend(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	done := reportKept(t.Context(), f.GetOrCreate("abc"), []byte("r"))
	awaitParked(t, f, "abc")

	first := watchServed(t, f.GetOrCreate("abc"), false, errors.New("stream broke"))
	requireUnanswered(t, done)

	second := watchServed(t, f.GetOrCreate("abc"), true, nil)
	assert.Equal(t, first.id, second.id)
	requireUnanswered(t, done)
	_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), ackReq(second.id))
	require.NoError(t, err)
	require.NoError(t, requireAnswered(t, done))
}

// Test_keptCompletionHandedOffOnRetire: the actor retires, as when placement
// moves its key, while a kept completion waits. Its call fails, so its caller
// sends it to the key's new owner, and the completion is handed off there
// too, in case the caller does not. The copy sent again joins the handed-off
// one: one completion is served, and both calls are answered once it is.
func Test_keptCompletionHandedOffOnRetire(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	e := f.GetOrCreate("abc").(*executor)
	done := reportKeptID(t.Context(), e, []byte("r"), "d1")
	awaitParked(t, f, "abc")

	e.halt(t.Context())
	err := requireAnswered(t, done)
	require.True(t, targeterrors.IsClosed(err), "err: %v", err)
	require.Eventually(t, func() bool { return parkedOn(f, "abc") }, 5*time.Second, 10*time.Millisecond,
		"the kept completion was not handed off")

	again := reportKeptID(t.Context(), f.GetOrCreate("abc"), []byte("r"), "d1")
	requireUnanswered(t, again)
	assert.Equal(t, []byte("r"), watchOnce(t, f, "abc", TaskTypeWorkflow))
	require.NoError(t, requireAnswered(t, again))
	requireNothingServed(t, func() targets.Interface { return f.GetOrCreate("abc") }, true)
}

// Test_keptCompletionHandedOffOnRetireWhileAckOutstanding: the watcher was
// sent the completion and has not acknowledged it when the actor retires. The
// call fails, and the completion is handed off: the watcher's next stream on
// the key's new owner is served it.
func Test_keptCompletionHandedOffOnRetireWhileAckOutstanding(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	e := f.GetOrCreate("abc").(*executor)
	done := reportKept(t.Context(), e, []byte("r"))
	awaitParked(t, f, "abc")
	watchServed(t, e, true, nil)

	e.halt(t.Context())
	err := requireAnswered(t, done)
	require.True(t, targeterrors.IsClosed(err), "err: %v", err)
	require.Eventually(t, func() bool { return parkedOn(f, "abc") }, 5*time.Second, 10*time.Millisecond,
		"the kept completion was not handed off")
	assert.Equal(t, []byte("r"), watchOnce(t, f, "abc", TaskTypeWorkflow))
}

// Test_keptCompletionStaysWhenCallEnds: the call of a kept completion ends,
// as when its caller died or a placement round drained it. The completion
// stays parked for its waiter, as one that is not kept, so a worker that does
// not report it again loses nothing.
func Test_keptCompletionStaysWhenCallEnds(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	ctx, cancel := context.WithCancel(t.Context())
	done := reportKept(ctx, f.GetOrCreate("abc"), []byte("r"))
	awaitParked(t, f, "abc")

	cancel()
	err := requireAnswered(t, done)
	require.True(t, targeterrors.IsClosed(err), "err: %v", err)
	require.True(t, parkedOn(f, "abc"), "the completion went with its call")

	s := watchServed(t, f.GetOrCreate("abc"), false, nil)
	assert.Equal(t, []byte("r"), s.data)
}

// Test_keptCompletionWhoseCallEndedExpires: nothing takes a kept completion
// whose call ended. It is dropped after the park timeout.
func Test_keptCompletionWhoseCallEndedExpires(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	f.parkTimeout = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := reportKept(ctx, f.GetOrCreate("abc"), []byte("r"))
	awaitParked(t, f, "abc")
	cancel()
	requireAnswered(t, done)

	require.Eventually(t, func() bool { return !parkedOn(f, "abc") }, 5*time.Second, 10*time.Millisecond)
}

// Test_keptCompletionWhoseCallEndedHandedOff: the actor retires after the call
// of a kept completion ended. Nothing sends that completion again, so it is
// handed off to the key's owner like any other.
func Test_keptCompletionWhoseCallEndedHandedOff(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	e := f.GetOrCreate("abc").(*executor)
	ctx, cancel := context.WithCancel(t.Context())
	done := reportKept(ctx, e, []byte("r"))
	awaitParked(t, f, "abc")
	cancel()
	requireAnswered(t, done)

	e.halt(t.Context())
	assert.Equal(t, []byte("r"), watchOnce(t, f, "abc", TaskTypeWorkflow))
}

// Test_keptCompletionSentAgainWaitsOnParked: the caller of a kept completion
// sends it again with the same delivery ID after its first call ended. The
// second call waits on the parked completion, and no second copy parks.
func Test_keptCompletionSentAgainWaitsOnParked(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	ctx, cancel := context.WithCancel(t.Context())
	first := reportKeptID(ctx, f.GetOrCreate("abc"), []byte("r"), "d1")
	awaitParked(t, f, "abc")
	cancel()
	requireAnswered(t, first)

	again := reportKeptID(t.Context(), f.GetOrCreate("abc"), []byte("r"), "d1")
	requireUnanswered(t, again)

	res, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	require.Equal(t, int32(codes.OK), res.GetStatus().GetCode())
	require.NoError(t, requireAnswered(t, again))
	assert.False(t, parkedOn(f, "abc"), "a second copy parked")
}

// Test_keptCompletionSentAgainAfterTaken: a waiter took a kept completion
// whose call's answer was lost, and its caller sends it again. The call is
// answered at once.
func Test_keptCompletionSentAgainAfterTaken(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	first := reportKeptID(t.Context(), f.GetOrCreate("abc"), []byte("r"), "d1")
	awaitParked(t, f, "abc")
	res, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	require.Equal(t, int32(codes.OK), res.GetStatus().GetCode())
	require.NoError(t, requireAnswered(t, first))

	again := reportKeptID(t.Context(), f.GetOrCreate("abc"), []byte("r"), "d1")
	require.NoError(t, requireAnswered(t, again))
	assert.False(t, parkedOn(f, "abc"), "a completion that a waiter took parked again")
}

// Test_handedOffCopyOfKeptCompletionDropped: a retiring actor hands a
// completion to the key's owner, where its caller's new call keeps it
// already. The handed-off copy is answered and does not park.
func Test_handedOffCopyOfKeptCompletionDropped(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	done := reportKeptID(t.Context(), f.GetOrCreate("abc"), []byte("r"), "d1")
	awaitParked(t, f, "abc")

	_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), handedOffReq("d1", []byte("r")))
	require.NoError(t, err)
	requireUnanswered(t, done)

	res, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	require.Equal(t, int32(codes.OK), res.GetStatus().GetCode())
	require.NoError(t, requireAnswered(t, done))
	assert.False(t, parkedOn(f, "abc"), "the handed-off copy parked")
}

// Test_keptCompletionForwardedToSibling: during a rolling upgrade, the waiter
// of an activity may rendezvous under the other version's key. A kept
// completion that finds no waiter is forwarded there too, as any other.
func Test_keptCompletionForwardedToSibling(t *testing.T) {
	t.Parallel()

	const key = "inst::5::0"
	f := newQueuedDeactivationHaltFactory(pending.New())
	req := internalsv1pb.NewInternalInvokeRequest(MethodComplete).
		WithActor(haltTestActorType, key).
		WithData([]byte("r")).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			MetadataTaskType: {TaskTypeActivity},
			MetadataKeep:     {strconv.FormatBool(true)},
		})
	go func() { _, _ = f.GetOrCreate(key).InvokeMethod(t.Context(), req) }()

	require.Eventually(t, func() bool { return parkedOn(f, siblingRendezvousKey(key)) },
		5*time.Second, 10*time.Millisecond, "the kept completion was not forwarded to the sibling key")
}

// Test_keptCompletionStaysForWaiterAfterParkTimeout: no waiter takes a kept
// completion within the park timeout. Its call is answered then, and the
// completion stays for a waiter that comes later.
func Test_keptCompletionStaysForWaiterAfterParkTimeout(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	f.parkTimeout = 300 * time.Millisecond
	done := reportKept(t.Context(), f.GetOrCreate("abc"), []byte("r"))
	awaitParked(t, f, "abc")

	require.NoError(t, requireAnswered(t, done))
	assert.Equal(t, []byte("r"), watchServed(t, f.GetOrCreate("abc"), false, nil).data)
}

// Test_keptCompletionAnsweredWithinKeepFor: the caller of a kept completion
// has only part of a park timeout left, as when an earlier call of the same
// report waited already. The call is answered within that, and the
// completion stays parked for its waiter.
func Test_keptCompletionAnsweredWithinKeepFor(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	f.parkTimeout = 10 * time.Second
	req := keptReq([]byte("r"))
	req.Metadata[MetadataKeepFor] = &internalsv1pb.ListStringValue{Values: []string{"200"}}
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), req)
		done <- err
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the call was not answered within what its caller had left")
	}
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Equal(t, []byte("r"), watchServed(t, f.GetOrCreate("abc"), false, nil).data)
}

// Test_keptCompletionExpiresUnwatched: a kept completion that no waiter took,
// and that no watcher came for, is dropped after its call was answered.
func Test_keptCompletionExpiresUnwatched(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	f.parkTimeout = 200 * time.Millisecond
	done := reportKept(t.Context(), f.GetOrCreate("abc"), []byte("r"))
	awaitParked(t, f, "abc")
	require.NoError(t, requireAnswered(t, done))

	require.Eventually(t, func() bool { return !parkedOn(f, "abc") }, 5*time.Second, 10*time.Millisecond)
	e := f.GetOrCreate("abc").(*executor)
	e.mu.Lock()
	defer e.mu.Unlock()
	assert.True(t, e.emptyLocked())
}

// Test_heldCompletionStaysWhileItsWatcherReturns: a watcher takes a parked
// completion late in its park timeout, and its stream breaks after the send.
// The watcher comes back after the completion's park timeout passed, but
// within the park timeout of its stream's end: the completion is still
// there for it.
func Test_heldCompletionStaysWhileItsWatcherReturns(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	f.parkTimeout = time.Second
	_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)

	time.Sleep(700 * time.Millisecond)
	assert.Equal(t, []byte("r"), watchServed(t, f.GetOrCreate("abc"), true, errors.New("stream broke")).data)
	time.Sleep(700 * time.Millisecond)
	assert.Equal(t, []byte("r"), watchServed(t, f.GetOrCreate("abc"), true, nil).data)
}

// Test_parkedCompletionExpires: a completion that is not kept, and that no
// waiter takes, is dropped after the park timeout.
func Test_parkedCompletionExpires(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	f.parkTimeout = 200 * time.Millisecond
	_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)
	require.True(t, parkedOn(f, "abc"))

	require.Eventually(t, func() bool { return !parkedOn(f, "abc") }, 5*time.Second, 10*time.Millisecond)
}

// Test_keptCompletionDeliveredInProcess: the waiter is registered here, so
// the kept completion is delivered at once.
func Test_keptCompletionDeliveredInProcess(t *testing.T) {
	t.Parallel()

	p := pending.New()
	f := newQueuedDeactivationHaltFactory(p)
	got := make(chan []byte, 1)
	t.Cleanup(p.RegisterCallback(PendingKey(TaskTypeWorkflow, "abc"), func(r pending.Result) {
		got <- r.Data
	}))

	done := reportKept(t.Context(), f.GetOrCreate("abc"), []byte("r"))
	require.NoError(t, requireAnswered(t, done))
	assert.Equal(t, []byte("r"), <-got)
}

// Test_keptCompletionRace races a kept completion's call with a claim, a
// watch stream that acknowledges, and the actor's retirement. Every call must
// be answered: without an error only when a waiter took the completion,
// otherwise with a closed error. A completion that no waiter took is handed
// off: it is never only dropped.
func Test_keptCompletionRace(t *testing.T) {
	t.Parallel()

	for range 200 {
		f := newQueuedDeactivationHaltFactory(pending.New())
		e := f.GetOrCreate("abc").(*executor)
		done := reportKept(t.Context(), e, []byte("r"))
		// Parked first: a halt that wins against the park itself refuses the
		// call before the actor accepts the completion, and its caller still
		// holds it.
		awaitParked(t, f, "abc")

		var taken atomic.Int32
		var wg sync.WaitGroup
		ctx, cancel := context.WithCancel(t.Context())
		wg.Add(3)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				res, err := e.InvokeMethod(ctx, claimReq(TaskTypeWorkflow))
				if err == nil && res.GetStatus().GetCode() == int32(codes.OK) {
					taken.Add(1)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			_ = e.InvokeStream(ctx, watchReq(true), func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
				taken.Add(1)
				_, _ = e.InvokeMethod(ctx, ackReq(deliveryOf(res.GetHeaders())))
				return true, nil
			})
		}()
		go func() {
			defer wg.Done()
			e.halt(ctx)
		}()

		err := requireAnswered(t, done)
		cancel()
		wg.Wait()
		if err == nil {
			require.Positive(t, taken.Load(), "the call was answered without a taker")
		} else {
			require.True(t, targeterrors.IsClosed(err), "err: %v", err)
		}
		if taken.Load() == 0 {
			require.Eventually(t, func() bool { return parkedOn(f, "abc") }, 5*time.Second, time.Millisecond,
				"a kept completion that no waiter took was dropped on retirement")
		}
	}
}

// Test_haltDoesNotForwardClaimedCopy covers the copy that a claim parks for a
// stale watch stream. A halt must not hand it to the key's new owner: a
// waiter already took that result.
func Test_haltDoesNotForwardClaimedCopy(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	e := f.GetOrCreate("abc").(*executor)
	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)

	// A stale watch stream holds the watch lock while the claim runs; a
	// watcher of the other task type never takes this completion.
	e.watchLock <- struct{}{}
	res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	require.Equal(t, int32(codes.OK), res.GetStatus().GetCode())
	require.True(t, parkedOn(f, "abc"), "the claim must park a copy for the stale watch stream")
	<-e.watchLock

	e.halt(t.Context())
	requireNothingServed(t, func() targets.Interface { return f.GetOrCreate("abc") }, true)
}

// Test_keptCompletionSentAgainAfterActorDeactivated: a waiter took a kept
// completion, and its actor deactivated, as it does once it holds nothing.
// The completion's caller sends it again to the key, which reaches a fresh
// actor: the call is answered at once.
func Test_keptCompletionSentAgainAfterActorDeactivated(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	e := f.GetOrCreate("abc").(*executor)
	first := reportKeptID(t.Context(), e, []byte("r"), "d1")
	awaitParked(t, f, "abc")
	res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	require.Equal(t, int32(codes.OK), res.GetStatus().GetCode())
	require.NoError(t, requireAnswered(t, first))
	e.halt(t.Context())

	fresh := f.GetOrCreate("abc")
	require.NotSame(t, e, fresh)
	again := reportKeptID(t.Context(), fresh, []byte("r"), "d1")
	require.NoError(t, requireAnswered(t, again))
	assert.False(t, parkedOn(f, "abc"), "a completion that a waiter took parked again")
}

// Test_keptCompletionAnsweredByDeadlineWhileSlotTaken: the actor's slot holds
// a completion that nothing takes, so a kept completion cannot park. Its call
// is still answered by what its caller had left, and the completion is kept
// beside the other one for its waiter.
func Test_keptCompletionAnsweredByDeadlineWhileSlotTaken(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	f.parkTimeout = 10 * time.Second
	_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("first")))
	require.NoError(t, err)

	req := keptReq([]byte("second"))
	req.Metadata[MetadataKeepFor] = &internalsv1pb.ListStringValue{Values: []string{"300"}}
	done := make(chan error, 1)
	go func() {
		_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), req)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the call waited for the slot past what its caller had left")
	}

	got := [][]byte{
		watchServed(t, f.GetOrCreate("abc"), false, nil).data,
		watchServed(t, f.GetOrCreate("abc"), false, nil).data,
	}
	assert.ElementsMatch(t, [][]byte{[]byte("first"), []byte("second")}, got)
}

// Test_keptCompletionWithNoTimeLeftAnsweredAtOnce: a report whose time is
// spent arrives while the actor's slot holds a completion that nothing
// takes. The call is answered at once, and the completion kept for its
// waiter.
func Test_keptCompletionWithNoTimeLeftAnsweredAtOnce(t *testing.T) {
	t.Parallel()

	f := newQueuedDeactivationHaltFactory(pending.New())
	_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("first")))
	require.NoError(t, err)

	req := keptReq([]byte("second"))
	req.Metadata[MetadataKeepFor] = &internalsv1pb.ListStringValue{Values: []string{"0"}}
	done := make(chan error, 1)
	go func() {
		_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), req)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		require.Fail(t, "a report with no time left waited for the slot")
	}
	assert.Equal(t, []byte("second"), watchServed(t, f.GetOrCreate("abc"), false, nil).data)
}

// Test_keptCompletionRefusedByRetiringActor: the actor is retiring, and a
// completion it held was put back after its first drain. A report of the same
// result arrives: it is refused at once, rather than joining a wait that
// nothing settles, which would hold the retirement, and the placement round
// behind it, for the park timeout.
func Test_keptCompletionRefusedByRetiringActor(t *testing.T) {
	t.Parallel()

	e, _ := newClaimTestExecutor(t)
	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")).
		WithMetadata(map[string][]string{MetadataDelivery: {"x"}}))
	require.NoError(t, err)
	assert.Equal(t, []byte("r"), watchServed(t, e, false, errors.New("stream broke")).data)

	e.mu.Lock()
	close(e.closeCh)
	e.mu.Unlock()

	req := keptReq([]byte("r"))
	req.Metadata[MetadataDelivery] = &internalsv1pb.ListStringValue{Values: []string{"x"}}
	done := make(chan error, 1)
	go func() {
		_, err := e.complete(t.Context(), req)
		done <- err
	}()
	select {
	case err := <-done:
		require.True(t, targeterrors.IsClosed(err), "err: %v", err)
	case <-time.After(2 * time.Second):
		require.Fail(t, "a report joined a wait on a retiring actor")
	}
}
