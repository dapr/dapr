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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

// siblingReq is a completion forwarded from the task's key in the other
// format: forwarded, without a handoff count.
func siblingReq(data []byte) *internalsv1pb.InternalInvokeRequest {
	return internalsv1pb.NewInternalInvokeRequest(MethodComplete).
		WithActor("dapr.internal.default.test.executor", "abc").
		WithData(data).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			MetadataTaskType:  {TaskTypeActivity},
			MetadataForwarded: {forwardedValue},
		})
}

// Test_siblingCopyExpires covers a copy forwarded from the task's key in the
// other format that nothing takes, as on a cluster of one daprd version. It
// is dropped once its park window ends, and the actor deactivates.
func Test_siblingCopyExpires(t *testing.T) {
	t.Parallel()

	e, f := newClaimTestExecutor(t)
	f.siblingPark = 50 * time.Millisecond

	_, err := e.InvokeMethod(t.Context(), siblingReq([]byte("copy")))
	require.NoError(t, err)

	select {
	case got := <-f.deactivateCh:
		require.Same(t, e, got)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the actor that holds the sibling copy did not deactivate")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	assert.Empty(t, e.completeCh, "the sibling copy is still parked")
}

// Test_siblingCopyExpiryKeepsOtherCompletion covers a sibling copy that a
// claim took within its park window. When the window ends, a completion
// parked since then for the key's own waiter stays.
func Test_siblingCopyExpiryKeepsOtherCompletion(t *testing.T) {
	t.Parallel()

	e, f := newClaimTestExecutor(t)
	f.siblingPark = time.Hour

	_, err := e.InvokeMethod(t.Context(), siblingReq([]byte("copy")))
	require.NoError(t, err)
	res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeActivity))
	require.NoError(t, err)
	require.Equal(t, []byte("copy"), res.GetMessage().GetData().GetValue())
	id := deliveryOf(res.GetHeaders())
	require.NotEmpty(t, id)
	for len(f.deactivateCh) > 0 {
		<-f.deactivateCh
	}

	_, err = e.InvokeMethod(t.Context(), completeReq(TaskTypeActivity, []byte("result")))
	require.NoError(t, err)

	e.expireSibling(id)
	assert.Len(t, e.completeCh, 1, "the end of the sibling copy's window dropped another completion")
	assert.Empty(t, f.deactivateCh)
	res, err = e.InvokeMethod(t.Context(), claimReq(TaskTypeActivity))
	require.NoError(t, err)
	assert.Equal(t, []byte("result"), res.GetMessage().GetData().GetValue())
}

// Test_siblingCopyTakenByWatchStays covers a sibling copy that a watch
// stream took within its park window, and whose send failed. It is kept for
// the next watch stream: the end of its window does not drop it.
func Test_siblingCopyTakenByWatchStays(t *testing.T) {
	t.Parallel()

	e, f := newClaimTestExecutor(t)
	f.siblingPark = time.Hour

	_, err := e.InvokeMethod(t.Context(), siblingReq([]byte("copy")))
	require.NoError(t, err)

	first := watchActivity(t, e, errors.New("stream broke"))
	require.Equal(t, []byte("copy"), first.data)

	e.expireSibling(first.id)
	second := watchActivity(t, e, nil)
	assert.Equal(t, []byte("copy"), second.data)
	assert.Equal(t, first.id, second.id)
}

// watchActivity runs one activity watch stream that acknowledges deliveries
// on e and returns what it was served. The stream answers the send with
// sendErr.
func watchActivity(t *testing.T, e *executor, sendErr error) served {
	t.Helper()
	got := make(chan served, 1)
	go func() {
		_ = e.InvokeStream(t.Context(),
			internalsv1pb.NewInternalInvokeRequest(MethodWatchComplete).
				WithActor("dapr.internal.default.test.executor", "abc").
				WithContentType(invokev1.ProtobufContentType).
				WithMetadata(map[string][]string{
					MetadataTaskType:  {TaskTypeActivity},
					MetadataWatchAcks: {"true"},
				}),
			func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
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
