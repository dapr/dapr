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
	"google.golang.org/grpc/codes"

	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

// Test_haltNonHostedReportsMovedWaiters covers a waiter that registered in
// this host's pending map while its key was local. When a rebalance moves
// the key, the waiter must be told, even though no executor actor for the
// key is in this host's table.
func Test_haltNonHostedReportsMovedWaiters(t *testing.T) {
	t.Parallel()

	p := pending.New()
	f := newHaltTestFactory(t, p)

	moved := map[string]int{}
	for _, k := range []struct{ taskType, key string }{
		{TaskTypeActivity, "wf::1::0"},
		{TaskTypeActivity, "wf::2::0"},
		{TaskTypeWorkflow, "wf|with|bars"},
	} {
		pk := PendingKey(k.taskType, k.key)
		dereg := p.RegisterMovable(pk, func(pending.Result) {}, func() { moved[pk]++ })
		t.Cleanup(dereg)
	}

	var looked []string
	require.NoError(t, f.HaltNonHosted(t.Context(), func(req *api.LookupActorRequest) bool {
		assert.Equal(t, haltTestActorType, req.ActorType)
		looked = append(looked, req.ActorID)
		return req.ActorID == "wf::2::0"
	}))

	assert.ElementsMatch(t, []string{"wf::1::0", "wf::2::0", "wf|with|bars"}, looked,
		"each waiter's executor actor ID must be looked up, task type removed")
	assert.Equal(t, map[string]int{
		PendingKey(TaskTypeActivity, "wf::1::0"):     1,
		PendingKey(TaskTypeWorkflow, "wf|with|bars"): 1,
	}, moved)
}

func watchReq(taskType string) *internalsv1pb.InternalInvokeRequest {
	return internalsv1pb.NewInternalInvokeRequest(MethodWatchComplete).
		WithActor("dapr.internal.default.test.executor", "abc").
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{MetadataTaskType: {taskType}})
}

func expiriesOf(e *executor) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.expiries)
}

// Test_parkedCompletionExpires covers a completion that parks on an executor
// actor with no waiter. It is kept for parkedTTL, so a waiter that attaches
// late still gets it, and dropped after, so it does not leak. Whatever takes
// it first stops its timer, so a taken completion is not held for parkedTTL.
func Test_parkedCompletionExpires(t *testing.T) {
	t.Parallel()

	t.Run("kept until the TTL, then dropped and the actor deactivates", func(t *testing.T) {
		t.Parallel()

		e, f := newClaimTestExecutor(t)
		f.parkedTTL = 200 * time.Millisecond

		_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("late")))
		require.NoError(t, err)
		assert.Len(t, e.completeCh, 1)
		assert.Equal(t, 1, expiriesOf(e))

		require.Eventually(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return len(e.completeCh) == 0 && e.displaced == nil && len(e.expiries) == 0
		}, 5*time.Second, 10*time.Millisecond, "the unwatched completion must be dropped after the TTL")

		select {
		case got := <-f.deactivateCh:
			assert.Same(t, e, got)
		case <-time.After(5 * time.Second):
			require.Fail(t, "the actor must deactivate once its expired completion is dropped")
		}
	})

	t.Run("a displaced completion is dropped after the TTL too", func(t *testing.T) {
		t.Parallel()

		e, f := newClaimTestExecutor(t)
		f.parkedTTL = 200 * time.Millisecond

		_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("late")))
		require.NoError(t, err)
		res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeActivity))
		require.NoError(t, err)
		assert.Equal(t, int32(codes.NotFound), res.GetStatus().GetCode())
		e.mu.Lock()
		require.NotNil(t, e.displaced)
		e.mu.Unlock()

		require.Eventually(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.displaced == nil && len(e.expiries) == 0
		}, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("a claim takes it and stops its timer", func(t *testing.T) {
		t.Parallel()

		e, f := newClaimTestExecutor(t)
		f.parkedTTL = time.Hour

		_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("first")))
		require.NoError(t, err)
		res, err := e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
		require.NoError(t, err)
		assert.Equal(t, int32(codes.OK), res.GetStatus().GetCode())
		assert.Equal(t, []byte("first"), res.GetMessage().GetData().GetValue())
		assert.Equal(t, 0, expiriesOf(e))
	})

	t.Run("a watcher takes it and stops its timer", func(t *testing.T) {
		t.Parallel()

		e, f := newClaimTestExecutor(t)
		f.parkedTTL = time.Hour

		_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("watched")))
		require.NoError(t, err)

		got := make(chan []byte, 1)
		require.NoError(t, e.InvokeStream(t.Context(), watchReq(TaskTypeWorkflow),
			func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
				got <- res.GetMessage().GetData().GetValue()
				return true, nil
			}))
		assert.Equal(t, []byte("watched"), <-got)
		assert.Equal(t, 0, expiriesOf(e))
	})

	t.Run("deactivation stops its timer", func(t *testing.T) {
		t.Parallel()

		e, f := newClaimTestExecutor(t)
		f.parkedTTL = time.Hour

		_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("moving")))
		require.NoError(t, err)
		parked, _ := e.deactivate()
		assert.Len(t, parked, 1, "a retiring actor hands the completion on")
		assert.Equal(t, 0, expiriesOf(e))
	})

	t.Run("a late timer drops only the completion it was armed for", func(t *testing.T) {
		t.Parallel()

		e, f := newClaimTestExecutor(t)
		f.parkedTTL = time.Hour

		_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("first")))
		require.NoError(t, err)
		e.mu.Lock()
		var first *internalsv1pb.InternalInvokeResponse
		for d := range e.expiries {
			first = d
		}
		e.mu.Unlock()
		require.NotNil(t, first)
		_, err = e.InvokeMethod(t.Context(), claimReq(TaskTypeWorkflow))
		require.NoError(t, err)

		_, err = e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("second")))
		require.NoError(t, err)

		// The first completion's timer fires just as the claim took it: the
		// second, parked since, must stay.
		e.expireParked(first)
		require.Len(t, e.completeCh, 1)
		assert.Equal(t, 1, expiriesOf(e))
		got := <-e.completeCh
		assert.Equal(t, []byte("second"), got.GetMessage().GetData().GetValue())
	})
}

// Test_deliveredCompletionLeavesNothing covers the common case under the
// clustered deployment: a completion forwarded to the executor actor finds
// its waiter in the pending map. It must arm no drop timer, and once the
// actor deactivates nothing of it is left parked or handed on.
func Test_deliveredCompletionLeavesNothing(t *testing.T) {
	t.Parallel()

	e, f := newClaimTestExecutor(t)
	f.parkedTTL = time.Hour

	got := make(chan []byte, 1)
	dereg := f.pending.RegisterCallback(PendingKey(TaskTypeWorkflow, "abc"), func(res pending.Result) {
		got <- res.Data
	})
	t.Cleanup(dereg)

	_, err := e.InvokeMethod(t.Context(), completeReq(TaskTypeWorkflow, []byte("delivered")))
	require.NoError(t, err)
	assert.Equal(t, []byte("delivered"), <-got)
	assert.Equal(t, 0, expiriesOf(e), "a delivered completion must not arm a drop timer")

	select {
	case d := <-f.deactivateCh:
		assert.Same(t, e, d)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the actor must deactivate after delivering")
	}
	parked, _ := e.deactivate()
	for _, d := range parked {
		_, moves := nextHandoff(d.GetHeaders())
		assert.False(t, moves, "a delivered completion's copy must not be handed on")
	}
	assert.Empty(t, e.completeCh)
	assert.Nil(t, e.displaced)
	assert.Equal(t, 0, expiriesOf(e))
}
