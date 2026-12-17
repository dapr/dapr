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
		md[MetadataWatchAcks] = []string{"true"}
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
		parked, _ := e.deactivate()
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

// Test_ackBeforeHandedOffCopyDropsIt: the acknowledgement reaches the key's
// new owner before the copy that the retiring actor hands it. The copy is
// dropped when it arrives, and another delivery still parks.
func Test_ackBeforeHandedOffCopyDropsIt(t *testing.T) {
	t.Parallel()
	e, f := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), ackReq("d1"))
	require.NoError(t, err)
	_, err = e.InvokeMethod(t.Context(), handedOffReq("d1", []byte("r")))
	require.NoError(t, err)
	requireNothingServed(t, func() targets.Interface { return f.GetOrCreate("abc") }, true)

	_, err = e.InvokeMethod(t.Context(), handedOffReq("d2", []byte("s")))
	require.NoError(t, err)
	assert.Equal(t, served{data: []byte("s"), id: "d2"}, watchServed(t, f.GetOrCreate("abc"), true, nil))
}

// Test_ackWhileHandedOffCopyWaitsDropsIt: the copy that a retiring actor
// hands to the key's new owner waits there for the slot, which an earlier
// completion holds, when its acknowledgement arrives and finds no copy. Once
// the slot is freed, the copy must be dropped, not parked for a watcher that
// already received it.
func Test_ackWhileHandedOffCopyWaitsDropsIt(t *testing.T) {
	t.Parallel()
	e, f := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), handedOffReq("d1", []byte("first")))
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, cerr := e.InvokeMethod(t.Context(), handedOffReq("d2", []byte("second")))
		done <- cerr
	}()
	select {
	case cerr := <-done:
		require.Fail(t, "the copy did not wait for the slot", "error: %v", cerr)
	case <-time.After(300 * time.Millisecond):
	}

	_, err = e.InvokeMethod(t.Context(), ackReq("d2"))
	require.NoError(t, err)

	res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	assert.Equal(t, []byte("first"), res.GetMessage().GetData().GetValue())
	select {
	case cerr := <-done:
		require.NoError(t, cerr)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the copy still waits after the slot was freed")
	}
	requireNothingServed(t, func() targets.Interface { return f.GetOrCreate("abc") }, true)
}
