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

	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

func cancelTypes(canc []parkedCancel) []string {
	types := make([]string, 0, len(canc))
	for _, c := range canc {
		types = append(types, c.taskType)
	}
	return types
}

func typedWatchReq(taskType string) *internalsv1pb.InternalInvokeRequest {
	return internalsv1pb.NewInternalInvokeRequest(MethodWatchComplete).
		WithActor(haltTestActorType, "abc").
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			MetadataTaskType:  {taskType},
			MetadataWatchAcks: {strconv.FormatBool(true)},
		})
}

// typedWatch runs a watch stream of taskType on e until it is served or ctx
// ends, and returns what it was served (nil if nothing).
func typedWatch(ctx context.Context, e *executor, taskType string, sendErr error) *internalsv1pb.InternalInvokeResponse {
	var got *internalsv1pb.InternalInvokeResponse
	_ = e.InvokeStream(ctx, typedWatchReq(taskType), func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
		got = res
		return true, sendErr
	})
	return got
}

// Test_cancelOfOtherTypeDoesNotAbortWatch: a workflow whose instance ID
// equals an activity's executor key shares that executor actor. A
// cancellation of the workflow must not abort the activity's watch, which
// still gets the activity's completion, while a workflow watch is answered
// with the cancellation and its type.
func Test_cancelOfOtherTypeDoesNotAbortWatch(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), cancelReq(TaskTypeWorkflow))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	assert.Nil(t, typedWatch(ctx, e, TaskTypeActivity, nil), "the activity watch was answered by the workflow's cancellation")

	got := make(chan *internalsv1pb.InternalInvokeResponse, 1)
	go func() { got <- typedWatch(t.Context(), e, TaskTypeActivity, nil) }()
	_, err = e.InvokeMethod(t.Context(), completeReq(TaskTypeActivity, []byte("act")))
	require.NoError(t, err)
	select {
	case res := <-got:
		assert.Equal(t, int32(codes.OK), res.GetStatus().GetCode())
		assert.Equal(t, []byte("act"), res.GetMessage().GetData().GetValue())
	case <-time.After(5 * time.Second):
		require.Fail(t, "the activity watch did not get the activity's completion")
	}

	res := typedWatch(t.Context(), e, TaskTypeWorkflow, nil)
	assert.Equal(t, int32(codes.Aborted), res.GetStatus().GetCode())
	assert.Equal(t, []string{TaskTypeWorkflow}, res.GetHeaders()[MetadataTaskType].GetValues())
}

// Test_cancelOfOtherTypeDoesNotAbortClaim: the same for a claim.
func Test_cancelOfOtherTypeDoesNotAbortClaim(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), cancelReq(TaskTypeWorkflow))
	require.NoError(t, err)

	res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeActivity))
	require.NoError(t, err)
	assert.Equal(t, int32(codes.NotFound), res.GetStatus().GetCode())

	res, err = e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	assert.Equal(t, int32(codes.Aborted), res.GetStatus().GetCode())
}

// Test_cancelsOfBothTypesAreHandedOff: both task types sharing the actor are
// cancelled with no waiter on this host. A retiring actor hands both off.
func Test_cancelsOfBothTypesAreHandedOff(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	for _, tt := range []string{TaskTypeWorkflow, TaskTypeActivity} {
		_, err := e.InvokeMethod(t.Context(), cancelReq(tt))
		require.NoError(t, err)
	}
	_, _, canc := e.deactivate()
	assert.ElementsMatch(t, []string{TaskTypeWorkflow, TaskTypeActivity}, cancelTypes(canc))
}

// Test_cancelWhoseSendFailedIsHandedOff: a watch stream is answered with a
// cancellation and the send fails. The cancellation was not served, so a
// retiring actor still hands it off.
func Test_cancelWhoseSendFailedIsHandedOff(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), cancelReq(TaskTypeWorkflow))
	require.NoError(t, err)
	res := typedWatch(t.Context(), e, TaskTypeWorkflow, errors.New("stream broke"))
	require.Equal(t, int32(codes.Aborted), res.GetStatus().GetCode())

	_, _, canc := e.deactivate()
	assert.Equal(t, []string{TaskTypeWorkflow}, cancelTypes(canc))
}

// Test_completionBeatsCancellation: a task's completion parked before its
// cancellation is its result. A watch stream gets the completion, which does
// not run the task again.
func Test_completionBeatsCancellation(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("r")))
	require.NoError(t, err)
	_, err = e.InvokeMethod(t.Context(), cancelReq(TaskTypeWorkflow))
	require.NoError(t, err)

	res := typedWatch(t.Context(), e, TaskTypeWorkflow, nil)
	assert.Equal(t, int32(codes.OK), res.GetStatus().GetCode())
	assert.Equal(t, []byte("r"), res.GetMessage().GetData().GetValue())
}

// Test_retireDuringFailedCancelSendHandsItOff: a watch stream is sending a
// cancellation when the actor retires, and the send fails. The cancellation
// was not served, so the retirement hands it off.
func Test_retireDuringFailedCancelSendHandsItOff(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), cancelReq(TaskTypeWorkflow))
	require.NoError(t, err)

	sending, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = e.InvokeStream(t.Context(), typedWatchReq(TaskTypeWorkflow), func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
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

	retired := make(chan []parkedCancel, 1)
	go func() {
		_, _, canc := e.deactivate()
		retired <- canc
	}()
	awaitRetirementDrain(t, e)
	close(release)

	select {
	case canc := <-retired:
		assert.Equal(t, []string{TaskTypeWorkflow}, cancelTypes(canc))
	case <-time.After(5 * time.Second):
		require.Fail(t, "the retirement did not finish")
	}
}

// Test_claimDuringFailedCancelSendKeepsItServed: a claim of the task type is
// answered with the cancellation while a watch stream is sending it, and the
// send then fails. The claim was served it, so a retirement must not hand
// it off, where it could reach a later attempt.
func Test_claimDuringFailedCancelSendKeepsItServed(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), cancelReq(TaskTypeWorkflow))
	require.NoError(t, err)

	sending, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = e.InvokeStream(t.Context(), typedWatchReq(TaskTypeWorkflow), func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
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

	res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	require.Equal(t, int32(codes.Aborted), res.GetStatus().GetCode())

	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the watch stream did not end")
	}

	_, _, canc := e.deactivate()
	assert.Empty(t, canc, "a retirement hands off a cancellation that a claim was served")
}

// Test_blockedCompleterSeesEarlierCancel: a completion finds the slot taken
// by an earlier one, and a cancellation of its task type was recorded
// before it arrived. It ends at once instead of waiting for the slot.
func Test_blockedCompleterSeesEarlierCancel(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("first")))
	require.NoError(t, err)
	_, err = e.InvokeMethod(t.Context(), cancelReq(TaskTypeWorkflow))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = e.InvokeMethod(ctx, completeReq(TaskTypeWorkflow, []byte("second")))
	require.ErrorIs(t, err, errCanceledBeforeSent)
}

// Test_blockedCompleterIgnoresOtherTypeCancel: a completion waits for the
// slot, and only the colliding other task type was cancelled. It keeps
// waiting, and parks once the slot is freed.
func Test_blockedCompleterIgnoresOtherTypeCancel(t *testing.T) {
	t.Parallel()
	e, _ := newClaimTestExecutor(t)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("first")))
	require.NoError(t, err)
	_, err = e.InvokeMethod(t.Context(), cancelReq(TaskTypeActivity))
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, cerr := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("second")))
		done <- cerr
	}()
	select {
	case cerr := <-done:
		require.Fail(t, "the completion ended while the slot was taken", "error: %v", cerr)
	case <-time.After(300 * time.Millisecond):
	}

	res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
	require.NoError(t, err)
	assert.Equal(t, []byte("first"), res.GetMessage().GetData().GetValue())
	select {
	case cerr := <-done:
		require.NoError(t, cerr)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the completion did not park once the slot was freed")
	}
}
