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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

func watchReq(acks bool) *internalsv1pb.InternalInvokeRequest {
	md := map[string][]string{MetadataTaskType: {TaskTypeWorkflow}}
	if acks {
		md[MetadataWatchAcks] = []string{strconv.FormatBool(true)}
	}
	return internalsv1pb.NewInternalInvokeRequest(MethodWatchComplete).
		WithActor(haltTestActorType, "abc").
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(md)
}

func ackReq(id string) *internalsv1pb.InternalInvokeRequest {
	return internalsv1pb.NewInternalInvokeRequest(MethodAck).
		WithActor(haltTestActorType, "abc").
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			MetadataTaskType: {TaskTypeWorkflow},
			MetadataDelivery: {id},
		})
}

type served struct {
	data []byte
	id   string
}

// awaitRetirementDrain returns once a retirement of e has closed it and
// taken what it held at the close, which happen in one critical section
// under mu, and is waiting for the calls still in flight.
func awaitRetirementDrain(t *testing.T, e *executor) {
	t.Helper()
	select {
	case <-e.closeCh:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the retirement did not close the actor")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	require.True(t, e.closedLocked())
}

// handedOffReq is the completion a retiring actor hands to the key's new
// owner after sending it under the delivery ID id.
func handedOffReq(id string, data []byte) *internalsv1pb.InternalInvokeRequest {
	return internalsv1pb.NewInternalInvokeRequest(MethodComplete).
		WithActor(haltTestActorType, "abc").
		WithData(data).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			MetadataTaskType:  {TaskTypeWorkflow},
			MetadataForwarded: {forwardedValue},
			MetadataHandoffs:  {"1"},
			MetadataDelivery:  {id},
		})
}

// watchServed runs one watch stream on a and returns what it was served. The
// stream answers the send with sendErr, as a broken remote stream does.
func watchServed(t *testing.T, a targets.Interface, acks bool, sendErr error) served {
	t.Helper()
	got := make(chan served, 1)
	go func() {
		_ = a.InvokeStream(t.Context(), watchReq(acks), func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
			got <- served{
				data: res.GetMessage().GetData().GetValue(),
				id:   deliveryOf(res.GetHeaders()),
			}
			return true, sendErr
		})
	}()
	select {
	case s := <-got:
		return s
	case <-time.After(5 * time.Second):
		require.Fail(t, "the watch stream was served nothing")
		return served{}
	}
}

// requireNothingServed watches for a while and fails if it is served
// anything. An actor that deactivated idle meanwhile is replaced by a fresh
// one from get, as the router's retry does.
func requireNothingServed(t *testing.T, get func() targets.Interface, acks bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	for {
		err := get().InvokeStream(ctx, watchReq(acks), func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
			assert.Failf(t, "the watch stream was served a completion", "data=%q", res.GetMessage().GetData().GetValue())
			return true, nil
		})
		if targeterrors.IsClosed(err) && ctx.Err() == nil {
			continue
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)
		return
	}
}

// Test_watchKeepsCompletionWhoseSendFailed: a watch stream takes the parked
// completion and its send fails, as when the stream to a remote watcher
// broke. The completion must stay for the next watch stream.
func Test_watchKeepsCompletionWhoseSendFailed(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)

	assert.Equal(t, []byte("r"), watchServed(t, e, false, errors.New("stream broke")).data)
	assert.Equal(t, []byte("r"), watchServed(t, e, false, nil).data)
	requireNothingServed(t, func() targets.Interface { return e }, false)
}

// Test_watchHoldsCompletionUntilAcked: a watcher that acknowledges
// deliveries is sent the completion, and the stream breaks after the send,
// before the watcher reads it. The completion must be served again, under
// the same delivery ID, until its acknowledgement arrives.
func Test_watchHoldsCompletionUntilAcked(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)

	first := watchServed(t, e, true, nil)
	assert.Equal(t, []byte("r"), first.data)
	require.NotEmpty(t, first.id)

	again := watchServed(t, e, true, nil)
	assert.Equal(t, first, again)

	_, err = e.InvokeMethod(t.Context(), ackReq(first.id))
	require.NoError(t, err)
	requireNothingServed(t, func() targets.Interface { return e }, true)
}

// Test_ackOfOtherDeliveryKeepsCompletion: an acknowledgement that matches no
// held completion (a duplicate, or one for another delivery) changes
// nothing.
func Test_ackOfOtherDeliveryKeepsCompletion(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)
	first := watchServed(t, e, true, nil)

	_, err = e.InvokeMethod(t.Context(), ackReq("another"))
	require.NoError(t, err)
	assert.Equal(t, first, watchServed(t, e, true, nil))
}

// Test_watcherWithoutAcksTakesCompletion: a watcher from a build without
// acknowledgements announces none. It is served as before: a successful
// send settles the completion.
func Test_watcherWithoutAcksTakesCompletion(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)

	assert.Equal(t, []byte("r"), watchServed(t, e, false, nil).data)
	requireNothingServed(t, func() targets.Interface { return e }, false)
	requireNothingServed(t, func() targets.Interface { return e }, true)
}

// Test_claimTakesHeldCompletion: a completion held for a watcher whose
// stream broke is also served to the co-located waiter's claim.
func Test_claimTakesHeldCompletion(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)
	watchServed(t, e, true, nil)

	res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	assert.Equal(t, []byte("r"), res.GetMessage().GetData().GetValue())
}

// Test_retireHandsOffHeldCompletion: placement moves the key while a
// completion is held for a watcher that has not acknowledged it. The
// completion follows the key under the same delivery ID, so the watcher's
// next stream on the new owner gets it and its acknowledgement there
// settles it.
func Test_retireHandsOffHeldCompletion(t *testing.T) {
	t.Parallel()
	f := newHaltTestFactory(t, pending.New())

	_, err := f.GetOrCreate("abc").InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)
	first := watchServed(t, f.GetOrCreate("abc"), true, nil)

	require.NoError(t, f.HaltNonHosted(t.Context(), func(*api.LookupActorRequest) bool { return false }))

	assert.Equal(t, first, watchServed(t, f.GetOrCreate("abc"), true, nil))
	_, err = f.GetOrCreate("abc").InvokeMethod(t.Context(), ackReq(first.id))
	require.NoError(t, err)
	requireNothingServed(t, func() targets.Interface { return f.GetOrCreate("abc") }, true)
}

// Test_retireDuringFailedSendKeepsCompletion: the actor retires while a
// watch stream is sending, and the send then fails. The completion the
// stream puts back must be among what the retirement hands off.
func Test_retireDuringFailedSendKeepsCompletion(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)

	sending, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = e.InvokeStream(t.Context(), watchReq(false), func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
			close(sending)
			<-release
			return true, errors.New("stream broke")
		})
	}()
	select {
	case <-sending:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the watch stream was served nothing")
	}

	retired := make(chan []*internalsv1pb.InternalInvokeResponse, 1)
	go func() {
		parked, _, _ := e.deactivate()
		retired <- parked
	}()
	awaitRetirementDrain(t, e)
	close(release)

	select {
	case parked := <-retired:
		require.Len(t, parked, 1)
		assert.Equal(t, []byte("r"), parked[0].GetMessage().GetData().GetValue())
	case <-time.After(5 * time.Second):
		require.Fail(t, "the retirement did not finish")
	}
}

// Test_ackSettlesHandedOffCopy: the actor that sent a completion retired
// before its watcher acknowledged it, and handed it to the key's new owner,
// where it is parked, or displaced by a claim of the other task type. The
// acknowledgement goes to the new owner and must settle that copy: no later
// watch stream or claim is served it.
func Test_ackSettlesHandedOffCopy(t *testing.T) {
	t.Parallel()

	for name, displace := range map[string]bool{"parked": false, "displaced": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, f := newClaimTestExecutor(t)

			_, err := e.InvokeMethod(t.Context(), handedOffReq("d1", []byte("r")))
			require.NoError(t, err)
			if displace {
				res, cerr := e.InvokeMethod(t.Context(), claimReq(TaskTypeActivity))
				require.NoError(t, cerr)
				require.Equal(t, int32(codes.NotFound), res.GetStatus().GetCode())
			}
			_, err = e.InvokeMethod(t.Context(), ackReq("d1"))
			require.NoError(t, err)

			requireNothingServed(t, func() targets.Interface { return f.GetOrCreate("abc") }, true)
			res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
			require.NoError(t, err)
			assert.Equal(t, int32(codes.NotFound), res.GetStatus().GetCode())
		})
	}
}

// Test_watchConfirmedFirst: a watcher that asks for a confirmation gets it as
// the stream's first message, before anything is parked, and the completion
// after it. A watcher that does not ask gets only the completion.
func Test_watchConfirmedFirst(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	req := watchReq(false)
	req.Metadata[MetadataWatchConfirm] = &internalsv1pb.ListStringValue{Values: []string{strconv.FormatBool(true)}}
	got := make(chan *internalsv1pb.InternalInvokeResponse, 2)
	go func() {
		_ = e.InvokeStream(t.Context(), req, func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
			got <- res
			_, confirm := res.GetHeaders()[MetadataWatchConfirm]
			return !confirm, nil
		})
	}()

	select {
	case res := <-got:
		assert.Contains(t, res.GetHeaders(), MetadataWatchConfirm)
		assert.Empty(t, res.GetMessage().GetData().GetValue())
	case <-time.After(5 * time.Second):
		require.Fail(t, "the watch was not confirmed")
	}

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)
	select {
	case res := <-got:
		assert.NotContains(t, res.GetHeaders(), MetadataWatchConfirm)
		assert.Equal(t, []byte("r"), res.GetMessage().GetData().GetValue())
	case <-time.After(5 * time.Second):
		require.Fail(t, "the completion was not served after the confirmation")
	}

	requireNothingServed(t, func() targets.Interface { return e }, false)
}

// Test_ackWithoutDeliveryLeavesNoActor: a follower's probe acknowledges no
// delivery on an actor that holds nothing. The actor deactivates rather than
// staying in the table.
func Test_ackWithoutDeliveryLeavesNoActor(t *testing.T) {
	t.Parallel()
	e, f := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), ackReq(""))
	require.NoError(t, err)
	select {
	case got := <-f.deactivateCh:
		assert.Same(t, e, got)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the actor that a probe created did not deactivate")
	}
}

// Test_deliveredCopyHeldByWatcherExpires: a completion is delivered in
// process while a watch stream that acknowledges deliveries is on the actor,
// so a copy is parked for it. The stream takes the copy and breaks, and its
// watcher never comes back. The copy is dropped once nobody watched it for
// the park timeout, and the actor holds nothing.
func Test_deliveredCopyHeldByWatcherExpires(t *testing.T) {
	t.Parallel()

	p := pending.New()
	f := newQueuedDeactivationHaltFactory(p)
	f.parkTimeout = 300 * time.Millisecond
	e := f.GetOrCreate("abc").(*executor)
	got := make(chan []byte, 1)
	t.Cleanup(p.RegisterCallback(PendingKey(TaskTypeWorkflow, "abc"), func(r pending.Result) {
		got <- r.Data
	}))

	served := make(chan struct{})
	go func() {
		_ = e.InvokeStream(t.Context(), watchReq(true), func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
			close(served)
			return true, errors.New("stream broke")
		})
	}()
	require.Eventually(t, func() bool { return len(e.watchLock) > 0 }, 5*time.Second, time.Millisecond)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)
	assert.Equal(t, []byte("r"), <-got)
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the watch stream was not served the copy")
	}

	require.Eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.idleLocked() && len(e.completeCh) == 0
	}, 5*time.Second, 10*time.Millisecond, "the copy held for a watcher that never came back stayed")
}

// Test_failedSendDoesNotHoldTakenCompletion: a watch stream without acks is
// sending a completion when a waiter takes another copy of the same result,
// and the send fails. The completion is settled: it is not held again.
func Test_failedSendDoesNotHoldTakenCompletion(t *testing.T) {
	t.Parallel()

	e, f := newClaimTestExecutor(t)
	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")).
		WithMetadata(map[string][]string{MetadataDelivery: {"x"}}))
	require.NoError(t, err)

	err = e.InvokeStream(t.Context(), watchReq(false), func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
		f.markTaken("abc", "x")
		return true, errors.New("stream broke")
	})
	require.Error(t, err)

	e.mu.Lock()
	defer e.mu.Unlock()
	assert.Empty(t, e.held, "a completion that a waiter took was held again")
}

// Test_probeKeepsActorWithUnservedCancellation: a follower's probe reaches an
// actor that holds only a cancellation that nothing served yet. The actor
// does not deactivate.
func Test_probeKeepsActorWithUnservedCancellation(t *testing.T) {
	t.Parallel()

	e, f := newClaimTestExecutor(t)
	_, err := e.InvokeMethod(t.Context(), cancelReq(TaskTypeActivity))
	require.NoError(t, err)
	for len(f.deactivateCh) > 0 {
		<-f.deactivateCh
	}

	_, err = e.InvokeMethod(context.Background(), ackReq(""))
	require.NoError(t, err)
	select {
	case <-f.deactivateCh:
		require.Fail(t, "the probe deactivated an actor that holds a cancellation")
	case <-time.After(300 * time.Millisecond):
	}
}
