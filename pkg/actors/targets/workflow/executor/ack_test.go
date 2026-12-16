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
	require.Eventually(t, e.closed.Load, 5*time.Second, time.Millisecond)
	close(release)

	select {
	case parked := <-retired:
		require.Len(t, parked, 1)
		assert.Equal(t, []byte("r"), parked[0].GetMessage().GetData().GetValue())
	case <-time.After(5 * time.Second):
		require.Fail(t, "the retirement did not finish")
	}
}
