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
	f.siblingPark = 100 * time.Millisecond

	_, err := e.InvokeMethod(t.Context(), siblingReq([]byte("copy")))
	require.NoError(t, err)
	res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeActivity))
	require.NoError(t, err)
	require.Equal(t, []byte("copy"), res.GetMessage().GetData().GetValue())
	for len(f.deactivateCh) > 0 {
		<-f.deactivateCh
	}

	_, err = e.InvokeMethod(t.Context(), completeReq(TaskTypeActivity, []byte("result")))
	require.NoError(t, err)

	assert.Never(t, func() bool {
		return len(e.completeCh) == 0 || len(f.deactivateCh) > 0
	}, 500*time.Millisecond, 10*time.Millisecond, "the end of the sibling copy's window dropped another completion")
	res, err = e.InvokeMethod(t.Context(), claimReq(TaskTypeActivity))
	require.NoError(t, err)
	assert.Equal(t, []byte("result"), res.GetMessage().GetData().GetValue())
}
