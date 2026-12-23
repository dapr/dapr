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
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	placementfake "github.com/dapr/dapr/pkg/actors/internal/placement/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report/reporttest"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api/protos"
)

const (
	unwaitedActivityType = "dapr.internal.default.test.activity"
	unwaitedKey          = "wf::3::0"
)

func newUnwaitedExecutor(t *testing.T) (*executor, *reporttest.State) {
	t.Helper()
	st := reporttest.New()
	f := &factory{
		actorType:    "dapr.internal.default.test.executor",
		deactivateCh: make(chan *executor, 10),
		pending:      pending.New(),
		reports:      report.New(st.Actors(), unwaitedActivityType),
	}
	e, ok := f.GetOrCreate(unwaitedKey).(*executor)
	require.True(t, ok)
	return e, st
}

func unwaitedReq(method string, md map[string][]string) *internalsv1pb.InternalInvokeRequest {
	return internalsv1pb.NewInternalInvokeRequest(method).
		WithActor("dapr.internal.default.test.executor", unwaitedKey).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(md)
}

func header(res *internalsv1pb.InternalInvokeResponse, key string) string {
	if v, ok := res.GetHeaders()[key]; ok && len(v.GetValues()) > 0 {
		return v.GetValues()[0]
	}
	return ""
}

func rowOf(t *testing.T, e *executor) *report.Row {
	t.Helper()
	row, _, err := e.reports.Load(t.Context(), unwaitedKey)
	require.NoError(t, err)
	return row
}

// An activity result with no waiter here is written as a report row before the
// answer, which says so; a copy is parked for a watcher of an older daprd.
func Test_completeUnwaited_writesRow(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)

	req := unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("result"))
	res, err := e.InvokeMethod(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, headerTrue, header(res, MetadataReportRow))
	assert.Empty(t, header(res, MetadataRefused))
	assert.Empty(t, header(res, MetadataSaved), "a row is not a save in the workflow")

	row := rowOf(t, e)
	require.NotNil(t, row)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, resultOf("result"), row.Reports[0].Response)
	assert.Len(t, e.completeCh, 1)
}

// A result for a waiter registered here is delivered, and the answer says so.
func Test_complete_delivered(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	got := make(chan []byte, 1)
	defer e.pending.RegisterDispatchCallback(PendingKey(TaskTypeActivity, unwaitedKey), nil, func(r pending.Result) bool {
		got <- r.Data
		return true
	})()

	req := unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("result"))
	res, err := e.InvokeMethod(t.Context(), req)
	require.NoError(t, err)
	assert.Empty(t, header(res, MetadataReportRow))
	assert.Equal(t, []byte("result"), <-got)
	assert.Nil(t, rowOf(t, e))
}

// A failed row write fails the call, so the sender retries, and parks no
// copy.
func Test_completeUnwaited_writeFails(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	st.Fail = errors.New("store down")

	req := unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("result"))
	_, err := e.InvokeMethod(t.Context(), req)
	require.ErrorContains(t, err, "store down")
	assert.Empty(t, e.completeCh)
	assert.Len(t, e.deactivateCh, 1, "an idle actor asks to deactivate")
}

// A nudge stream gets every report written as a row for its key, with its
// save time. It holds no watch lock: it takes no copy parked for a
// waiter of an older daprd.
func Test_watchNudge(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	nudges := make(chan *internalsv1pb.InternalInvokeResponse, 4)
	ended := make(chan error, 1)
	go func() {
		ended <- e.InvokeStream(ctx, unwaitedReq(MethodWatchComplete, map[string][]string{
			MetadataTaskType: {TaskTypeActivity},
			MetadataNudge:    {headerTrue},
		}), func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
			nudges <- res
			return false, nil
		})
	}()
	require.Eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.nudgeWatchers == 1
	}, 5*time.Second, 10*time.Millisecond)
	assert.Empty(t, e.watchLock)

	select {
	case hello := <-nudges:
		assert.Equal(t, headerTrue, header(hello, MetadataNudgeOpen), "the stream says it is open")
		assert.Empty(t, header(hello, MetadataReportRow))
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no hello")
	}

	for _, data := range []string{"one", "two"} {
		req := unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf(data))
		res, err := e.InvokeMethod(t.Context(), req)
		require.NoError(t, err)
		assert.Equal(t, headerTrue, header(res, MetadataReportRow))
		select {
		case n := <-nudges:
			assert.Equal(t, headerTrue, header(n, MetadataReportRow))
			assert.Equal(t, headerTrue, header(n, MetadataNudgeOpen))
			assert.Equal(t, resultOf(data), n.GetMessage().GetData().GetValue())
			assert.Empty(t, header(n, MetadataTokenless))
			reports := rowOf(t, e).Reports
			assert.Equal(t, strconv.FormatInt(reports[len(reports)-1].SavedMs, 10), header(n, MetadataSavedMs))
		case <-time.After(5 * time.Second):
			require.FailNow(t, "no nudge")
		}
	}
	e.mu.Lock()
	assert.Equal(t, []string{string(resultOf("two"))}, parkedData(e.waiting), "copies with a token are parked whatever nudge streams are attached")
	assert.Len(t, e.completeCh, 1)
	e.mu.Unlock()
	reports := rowOf(t, e).Reports
	require.Len(t, reports, 2)
	assert.Equal(t, resultOf("two"), reports[1].Response)

	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "nudge stream did not end")
	}
}

// A workflow completion with no waiter keeps the previous behaviour: parked,
// no row.
func Test_complete_workflowUnchanged(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	req := unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeWorkflow}}).WithData([]byte("turn"))
	res, err := e.InvokeMethod(t.Context(), req)
	require.NoError(t, err)
	assert.Empty(t, header(res, MetadataReportRow))
	assert.Nil(t, rowOf(t, e))
	assert.Len(t, e.completeCh, 1)
}

// With the slot holding an earlier result, a new one is written as a row and
// answered at once; its copy parks once a watcher of an older daprd takes the
// earlier one, as before.
func Test_completeUnwaited_waitsForSlot(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	complete := func(data string) *internalsv1pb.InternalInvokeResponse {
		res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf(data)))
		require.NoError(t, err)
		return res
	}
	complete("first")
	require.Len(t, e.completeCh, 1)

	res := complete("second")
	assert.Equal(t, headerTrue, header(res, MetadataReportRow), "answered without waiting for the slot")
	assert.Len(t, rowOf(t, e).Reports, 2)

	e.mu.Lock()
	first := <-e.completeCh
	e.slotFreedLocked()
	e.mu.Unlock()
	assert.Equal(t, resultOf("first"), first.GetMessage().GetData().GetValue())

	require.Eventually(t, func() bool { return len(e.completeCh) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, resultOf("second"), (<-e.completeCh).GetMessage().GetData().GetValue())
}

func completeActivity(t *testing.T, e *executor, data string) *internalsv1pb.InternalInvokeResponse {
	t.Helper()
	res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte(data)))
	require.NoError(t, err)
	return res
}

// resultOf returns an activity result of the key's task with output out and
// a completion token of its own, whose copy an owner keeps whatever waits.
func resultOf(out string) []byte {
	return activityResult("token of "+out, out)
}

// activityResult returns an activity result of the key's task with output
// out and completion token token, none when it is empty.
func activityResult(token, out string) []byte {
	b, err := proto.Marshal(&protos.ActivityResponse{
		InstanceId:      "wf",
		TaskId:          3,
		CompletionToken: token,
		Result:          wrapperspb.String(out),
	})
	if err != nil {
		panic(err)
	}
	return b
}

func parkedData(parked []*internalsv1pb.InternalInvokeResponse) []string {
	out := make([]string, 0, len(parked))
	for _, d := range parked {
		out = append(out, string(d.GetMessage().GetData().GetValue()))
	}
	return out
}

// A copy that waits for the slot keeps the actor from the idle deactivation
// that the end of a watch stream asks for, and is parked once the slot
// frees. Dropped with the actor, it would leave the watch stream of an older
// daprd waiting for a result that only the row holds.
func Test_completeUnwaited_waitingCopyKeepsActor(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	completeActivity(t, e, string(resultOf("first")))
	completeActivity(t, e, string(resultOf("second")))

	parked, _ := e.deactivate(true)
	assert.Empty(t, parked)
	require.False(t, e.closed.Load(), "the waiting copy keeps the actor")

	e.mu.Lock()
	<-e.completeCh
	e.slotFreedLocked()
	e.mu.Unlock()
	require.Eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return len(e.completeCh) == 1
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, resultOf("second"), (<-e.completeCh).GetMessage().GetData().GetValue())
}

// A halt hands off a copy that waits for the slot with the one parked.
func Test_completeUnwaited_haltHandsOffWaitingCopy(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	completeActivity(t, e, string(resultOf("first")))
	completeActivity(t, e, string(resultOf("second")))

	parked, _ := e.deactivate(false)
	assert.Equal(t, []string{string(resultOf("first")), string(resultOf("second"))}, parkedData(parked))
}

// A halt that closes the actor while a result's row is written hands off
// what was parked without that result's copy. The call then fails, as for
// any completion that reaches a closed actor, so that its sender delivers it
// again to the key's current actor.
func Test_completeUnwaited_closedDuringWrite(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	written := make(chan struct{}, 1)
	release := make(chan struct{})
	e.reports = report.New(reporttest.HeldActors(st, written, release), unwaitedActivityType)

	done := make(chan error, 1)
	go func() {
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("result")))
		done <- err
	}()
	select {
	case <-written:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the row was not written")
	}

	halted := make(chan []*internalsv1pb.InternalInvokeResponse, 1)
	go func() {
		parked, _ := e.deactivate(false)
		halted <- parked
	}()
	require.Eventually(t, e.closed.Load, 5*time.Second, time.Millisecond)
	close(release)

	err := <-done
	assert.True(t, targeterrors.IsClosed(err), "the sender delivers the result again: %v", err)
	assert.Empty(t, <-halted)
	assert.NotNil(t, rowOf(t, e), "the row stays written")
}

// A copy of a result with a completion token is parked, and stays, for the
// waiter of a daprd that predates report rows, which takes it on a watch
// stream or from the handoff when the key moves back to it, whatever nudge
// streams are attached: a nudge stream's dispatch may not be the one the
// result is for, and the waiter's engine checks the token. That holds for a
// copy parked before a nudge stream attached, and for a result that comes
// while one is.
func Test_completeUnwaited_copyKeptWithNudgeStream(t *testing.T) {
	nudge := func(t *testing.T, e *executor) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		go func() {
			_ = e.InvokeStream(ctx, unwaitedReq(MethodWatchComplete, map[string][]string{
				MetadataTaskType: {TaskTypeActivity},
				MetadataNudge:    {headerTrue},
			}), func(*internalsv1pb.InternalInvokeResponse) (bool, error) { return false, nil })
		}()
		require.Eventually(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.nudgeWatchers == 1
		}, 5*time.Second, time.Millisecond)
	}
	parked := func(e *executor) []string {
		e.mu.Lock()
		defer e.mu.Unlock()
		select {
		case d := <-e.completeCh:
			e.parkLocked(d)
			return []string{string(d.GetMessage().GetData().GetValue())}
		default:
			return nil
		}
	}

	t.Run("parked before the stream attached", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		completeActivity(t, e, string(resultOf("result")))
		nudge(t, e)
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, []string{string(resultOf("result"))}, parked(e))
	})

	t.Run("a result while the stream is attached", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		nudge(t, e)
		completeActivity(t, e, string(resultOf("result")))
		assert.Equal(t, []string{string(resultOf("result"))}, parked(e))
		assert.Len(t, rowOf(t, e).Reports, 1)
	})
}

// A copy that waits for the slot is not dropped, however long the slot stays
// full: it is parked once the slot frees.
func Test_completeUnwaited_waitingCopyKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		completeActivity(t, e, string(resultOf("first")))
		completeActivity(t, e, string(resultOf("second")))

		time.Sleep(time.Hour)
		synctest.Wait()
		e.mu.Lock()
		require.Equal(t, []string{string(resultOf("second"))}, parkedData(e.waiting), "the copy still waits for the slot")
		<-e.completeCh
		e.slotFreedLocked()
		e.mu.Unlock()

		synctest.Wait()
		e.mu.Lock()
		assert.Empty(t, e.waiting)
		assert.Equal(t, resultOf("second"), (<-e.completeCh).GetMessage().GetData().GetValue())
		e.mu.Unlock()
		e.deactivate(false)
	})
}

// Taken drops the copies of the result the key's dispatcher took from its
// row, parked or waiting for the slot, by its completion token, which a
// ResultTooLarge failure saved in place of the result shares. Other copies
// stay, and a copy of the taken result that comes after the call is not
// parked. A copy with no token is not kept at all with no result watcher of
// an older daprd waiting for it (see keepCopyLocked). The actor deactivates
// once nothing keeps it.
func Test_dropTaken(t *testing.T) {
	result := func(token, out string) string {
		b, err := proto.Marshal(&protos.ActivityResponse{
			InstanceId:      "wf",
			TaskId:          3,
			CompletionToken: token,
			Result:          wrapperspb.String(out),
		})
		require.NoError(t, err)
		return string(b)
	}
	taken := func(t *testing.T, e *executor, data string) {
		t.Helper()
		_, err := e.InvokeMethod(t.Context(), TakenRequest(haltTestActorType, unwaitedKey, []byte(data)))
		require.NoError(t, err)
	}
	copies := func(e *executor) []string {
		e.mu.Lock()
		defer e.mu.Unlock()
		var out []string
		select {
		case d := <-e.completeCh:
			e.parkLocked(d)
			out = append(out, string(d.GetMessage().GetData().GetValue()))
		default:
		}
		return append(out, parkedData(e.waiting)...)
	}

	t.Run("the parked copy, by token", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		completeActivity(t, e, result("t1", "a"))
		completeActivity(t, e, result("t2", "b"))
		taken(t, e, result("t1", "too large"))
		require.Eventually(t, func() bool { return slices.Equal(copies(e), []string{result("t2", "b")}) }, 5*time.Second, time.Millisecond,
			"the other copy is parked in the freed slot")
		assert.False(t, e.closed.Load())
	})

	t.Run("a copy with no token", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		completeActivity(t, e, result("t1", "a"))
		completeActivity(t, e, result("", "b"))
		require.Nil(t, TakenRequest(haltTestActorType, unwaitedKey, []byte(result("", "b"))), "no Taken for a result with no token")
		taken(t, e, result("t2", "b"))
		assert.Equal(t, []string{result("t1", "a")}, copies(e))
	})

	t.Run("a result after the call", func(t *testing.T) {
		e, st := newUnwaitedExecutor(t)
		taken(t, e, result("t1", "a"))
		res := completeActivity(t, e, result("t1", "a"))
		assert.Equal(t, headerTrue, header(res, MetadataReportRow))
		assert.Empty(t, copies(e))
		assert.Nil(t, st.Raw(unwaitedActivityType, unwaitedKey, "report"), "not saved again")
	})

	t.Run("a result after the call that the local waiter rejects", func(t *testing.T) {
		e, st := newUnwaitedExecutor(t)
		t.Cleanup(e.pending.RegisterDispatchCallback(PendingKey(TaskTypeActivity, unwaitedKey), nil, func(pending.Result) bool { return false }))
		taken(t, e, result("t1", "a"))
		res := completeActivity(t, e, result("t1", "a"))
		assert.Equal(t, headerTrue, header(res, MetadataReportRow))
		assert.Nil(t, st.Raw(unwaitedActivityType, unwaitedKey, "report"), "not saved again")
	})

	t.Run("the last copy", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		completeActivity(t, e, result("t1", "a"))
		taken(t, e, result("t1", "a"))
		select {
		case got := <-e.deactivateCh:
			assert.Same(t, e, got)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the actor did not ask to deactivate")
		}
	})

	t.Run("a dropped waiting copy's goroutine ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e, _ := newUnwaitedExecutor(t)
			completeActivity(t, e, result("t1", "a"))
			completeActivity(t, e, result("t2", "b"))
			taken(t, e, result("t2", "b"))
			synctest.Wait()
			assert.Equal(t, []string{result("t1", "a")}, copies(e))
		})
	})

	t.Run("another result", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		completeActivity(t, e, result("t1", "a"))
		taken(t, e, result("t2", "b"))
		assert.Equal(t, []string{result("t1", "a")}, copies(e))
	})
}

// A claim for a result only leaves a parked cancellation for its waiter.
func Test_claimResultKeepsCancel(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodCancel, map[string][]string{MetadataTaskType: {TaskTypeActivity}}))
	require.NoError(t, err)

	res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodClaim, map[string][]string{
		MetadataTaskType:    {TaskTypeActivity},
		MetadataClaimResult: {headerTrue},
	}))
	require.NoError(t, err)
	assert.Equal(t, int32(codes.NotFound), res.GetStatus().GetCode())

	res, err = e.InvokeMethod(t.Context(), unwaitedReq(MethodClaim, map[string][]string{MetadataTaskType: {TaskTypeActivity}}))
	require.NoError(t, err)
	assert.Equal(t, int32(codes.Aborted), res.GetStatus().GetCode(), "the cancellation is still there for its waiter")
}

// A row written while the previous nudge is being sent gets its own nudge.
func Test_watchNudgeMissesNone(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sending := make(chan struct{})
	release := make(chan struct{})
	nudges := make(chan struct{}, 4)
	go func() {
		_ = e.InvokeStream(ctx, unwaitedReq(MethodWatchComplete, map[string][]string{
			MetadataTaskType: {TaskTypeActivity},
			MetadataNudge:    {headerTrue},
		}), func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
			if header(res, MetadataReportRow) != headerTrue {
				// The hello that says the stream is open.
				return false, nil
			}
			if len(nudges) == 0 {
				close(sending)
				<-release
			}
			nudges <- struct{}{}
			return false, nil
		})
	}()
	require.Eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.nudgeWatchers == 1
	}, 5*time.Second, 10*time.Millisecond)

	complete := func(data string) {
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf(data)))
		require.NoError(t, err)
	}
	complete("one")
	select {
	case <-sending:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no nudge for the first row")
	}
	complete("two")
	close(release)
	require.Eventually(t, func() bool { return len(nudges) == 2 }, 5*time.Second, 10*time.Millisecond,
		"the row written while the first nudge was being sent gets its own")
}

// A row write that the state store holds up ends when the actor closes, so a
// halt does not wait for it; the call fails and is forwarded again.
func Test_completeUnwaited_writeEndsOnClose(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	blocked := make(chan struct{})
	e.reports = report.New(reporttest.BlockingActors(st, blocked), unwaitedActivityType)

	done := make(chan error, 1)
	go func() {
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("x")))
		done <- err
	}()
	<-blocked
	e.mu.Lock()
	close(e.closeCh)
	e.mu.Unlock()
	select {
	case err := <-done:
		assert.True(t, targeterrors.IsClosed(err), "a closed actor's error, which a handoff and the router retry at the key's new owner: %v", err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the write did not end when the actor closed")
	}
}

// A result the waiter here discards, as another dispatch's result, is
// written as a report row for the dispatch it is for, not answered as
// delivered.
func Test_complete_rejectedWritesRow(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	defer e.pending.RegisterDispatchCallback(PendingKey(TaskTypeActivity, unwaitedKey), nil, func(pending.Result) bool { return false })()

	res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("other dispatch")))
	require.NoError(t, err)
	assert.Equal(t, headerTrue, header(res, MetadataReportRow))
	reports := rowOf(t, e).Reports
	require.Len(t, reports, 1)
	assert.Equal(t, resultOf("other dispatch"), reports[0].Response)
}

// A result-only claim takes nothing from this version's executor actor: what
// it parks is in a report row, for the watchers of older daprds. With nothing
// parked, an idle actor deactivates.
func Test_claimResult(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	claim := func() *internalsv1pb.InternalInvokeResponse {
		res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodClaim, map[string][]string{
			MetadataTaskType:    {TaskTypeActivity},
			MetadataClaimResult: {headerTrue},
		}))
		require.NoError(t, err)
		return res
	}
	assert.Equal(t, int32(codes.NotFound), claim().GetStatus().GetCode())
	require.Len(t, e.deactivateCh, 1, "an empty result-only claim lets the actor deactivate")
	<-e.deactivateCh

	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("result")))
	require.NoError(t, err)
	assert.Equal(t, int32(codes.NotFound), claim().GetStatus().GetCode())
	assert.Len(t, e.completeCh, 1, "the copy stays for an older watcher")
}

// A result the waiter here rejects is written as a row before the actor asks
// to deactivate: an actor that deactivates while the write is in flight must
// not cut it short, or the sender's retry finds the same order again.
func Test_complete_rejectedWrittenBeforeDeactivation(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	e.reports = report.New(reporttest.SlowActors(st, 200*time.Millisecond), unwaitedActivityType)
	defer e.pending.RegisterDispatchCallback(PendingKey(TaskTypeActivity, unwaitedKey), nil, func(pending.Result) bool { return false })()

	// Deactivate as soon as the actor asks, as the factory's queue does.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case a := <-e.deactivateCh:
				_ = a.Deactivate(ctx)
			}
		}
	}()

	res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("other dispatch")))
	require.NoError(t, err)
	assert.Equal(t, headerTrue, header(res, MetadataReportRow))
	row, _, err := report.New(st.Actors(), unwaitedActivityType).Load(t.Context(), unwaitedKey)
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Equal(t, resultOf("other dispatch"), row.Reports[0].Response)
}

// A claim that comes while a result with no waiter is being written does not
// get the actor deactivated under the write: the actor is not idle while a
// row write is in flight, and a deactivation asked for earlier waits.
func Test_completeUnwaited_writeNotCutByIdleDeactivation(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	e.reports = report.New(reporttest.SlowActors(st, 200*time.Millisecond), unwaitedActivityType)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case a := <-e.deactivateCh:
				_ = a.Deactivate(ctx)
			}
		}
	}()

	done := make(chan error, 1)
	go func() {
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("result")))
		done <- err
	}()
	require.Eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.pendingWrites == 1
	}, 5*time.Second, time.Millisecond)

	// An idle-looking claim, and a deactivation asked for directly.
	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodClaim, map[string][]string{
		MetadataTaskType:    {TaskTypeActivity},
		MetadataClaimResult: {headerTrue},
	}))
	require.NoError(t, err)
	require.NoError(t, e.Deactivate(t.Context()))

	require.NoError(t, <-done)
	row, _, err := report.New(st.Actors(), unwaitedActivityType).Load(t.Context(), unwaitedKey)
	require.NoError(t, err)
	require.NotNil(t, row)
}

// A nudge stream that attaches after a row was written in the actor's
// activation is not sent that report: it says only that it is open, which has
// its dispatcher read the row. The report came before the stream's dispatch
// waited for it, and can be a result that an earlier dispatch took already:
// the row does not record the stream's dispatch for it. A report that comes
// once the stream is attached is sent, and records it.
func Test_watchNudge_attachAfterWrite(t *testing.T) {
	for name, result := range map[string]func(string) []byte{
		"with a token": resultOf,
		"no token":     func(out string) []byte { return activityResult("", out) },
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := newUnwaitedExecutor(t)
			_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(result("early")))
			require.NoError(t, err)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			nudges := make(chan *internalsv1pb.InternalInvokeResponse, 2)
			go func() {
				_ = e.InvokeStream(ctx, unwaitedReq(MethodWatchComplete, map[string][]string{
					MetadataTaskType: {TaskTypeActivity},
					MetadataNudge:    {headerTrue},
				}), func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
					nudges <- res
					return false, nil
				})
			}()
			select {
			case n := <-nudges:
				assert.Equal(t, headerTrue, header(n, MetadataNudgeOpen))
				assert.Empty(t, header(n, MetadataReportRow), "every attach first says it is open")
			case <-time.After(5 * time.Second):
				require.FailNow(t, "no hello")
			}
			select {
			case n := <-nudges:
				require.FailNow(t, "a result that came before the stream attached was sent", "%v", n)
			case <-time.After(200 * time.Millisecond):
			}

			_, err = e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(result("late")))
			require.NoError(t, err)
			select {
			case n := <-nudges:
				assert.Equal(t, result("late"), n.GetMessage().GetData().GetValue())
			case <-time.After(5 * time.Second):
				require.FailNow(t, "a result that came while the stream was attached was not sent")
			}
		})
	}
}

// With a nudge stream and the watch stream of a daprd that predates report
// rows both attached, the result is still parked for the watch stream, which
// takes it: a nudge stream's dispatch may not be the one the result is for.
func Test_completeUnwaited_parksForOlderWatcherWithNudge(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() {
		_ = e.InvokeStream(ctx, unwaitedReq(MethodWatchComplete, map[string][]string{
			MetadataTaskType: {TaskTypeActivity},
			MetadataNudge:    {headerTrue},
		}), func(*internalsv1pb.InternalInvokeResponse) (bool, error) { return false, nil })
	}()
	watched := make(chan []byte, 1)
	go func() {
		_ = e.InvokeStream(ctx, unwaitedReq(MethodWatchComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}),
			func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
				watched <- res.GetMessage().GetData().GetValue()
				return true, nil
			})
	}()
	require.Eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.nudgeWatchers == 1 && len(e.watchLock) == 1
	}, 5*time.Second, time.Millisecond)

	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("result")))
	require.NoError(t, err)
	select {
	case data := <-watched:
		assert.Equal(t, resultOf("result"), data)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the older watch stream did not get the result")
	}
}

// A deactivation the actor asked for while idle does not close it once a
// nudge stream has attached since.
func Test_idleDeactivateKeepsNudgeStream(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_ = e.InvokeStream(ctx, unwaitedReq(MethodWatchComplete, map[string][]string{
			MetadataTaskType: {TaskTypeActivity},
			MetadataNudge:    {headerTrue},
		}), func(*internalsv1pb.InternalInvokeResponse) (bool, error) { return false, nil })
	}()
	require.Eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.nudgeWatchers == 1
	}, 5*time.Second, time.Millisecond)

	require.NoError(t, e.Deactivate(t.Context()))
	assert.False(t, e.closed.Load())
}

// Only a halt on the loss of placement marks every waiter orphaned: a halt
// with placement in place (a re-registration of the type, DeactivateAll, a
// shutdown) moves no key.
func Test_haltAllMarksOnPlacementLoss(t *testing.T) {
	for name, ready := range map[string]bool{"placement in place": true, "placement lost": false} {
		t.Run(name, func(t *testing.T) {
			var marked int
			f := &factory{
				actorType:    "dapr.internal.default.test.executor",
				deactivateCh: make(chan *executor, 10),
				placement:    placementfake.New().WithReady(func() bool { return ready }),
				onHaltAll:    func() { marked++ },
			}
			require.NoError(t, f.HaltAll(t.Context()))
			require.NoError(t, f.DeactivateAll(t.Context()))
			if ready {
				assert.Zero(t, marked)
			} else {
				assert.Equal(t, 2, marked)
			}
		})
	}
}

// A result its row has no room for is not saved in place of what the row
// holds: the row records the refusal instead, the call is answered as a
// report row, so the worker drops nothing, and nudge streams are told to read
// the row. A copy is still parked for a waiter of an older daprd.
func Test_completeUnwaited_rowFull(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	genuine := make([]byte, 300*1024)
	st.Put(unwaitedActivityType, unwaitedKey, "report", report.Row{Reports: []report.Report{{Response: genuine, SavedMs: time.Now().UnixMilli()}}})

	res := completeActivity(t, e, string(resultOf(string(make([]byte, 100*1024)))))
	assert.Equal(t, headerTrue, header(res, MetadataReportRow))
	row := rowOf(t, e)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, genuine, row.Reports[0].Response)
	require.Len(t, row.Refusals, 1)
	assert.WithinDuration(t, time.Now(), row.Refusals[0].At, time.Minute)
	e.mu.Lock()
	defer e.mu.Unlock()
	assert.Equal(t, uint64(1), e.nudgeGen, "nudge streams are told")
	assert.Empty(t, e.lastReport.Response, "with no report: they read the row")
	assert.Len(t, e.completeCh, 1)
}

// A completion keeps the time its result was first received: a copy handed
// off with its retiring actor is written as a row with that time, not the
// present one, is parked with it, and a handoff carries it on.
func Test_complete_keepsReceiveTime(t *testing.T) {
	st := reporttest.New()
	var lock sync.Mutex
	var handedOff []*internalsv1pb.InternalInvokeRequest
	rf := routerfake.New().WithCallWithoutRetriesFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
		lock.Lock()
		defer lock.Unlock()
		handedOff = append(handedOff, req)
		return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: int32(codes.OK)}}, nil
	})
	f := &factory{
		actorType:    haltTestActorType,
		actors:       actorsfake.New().WithRouter(func(context.Context) (router.Interface, error) { return rf, nil }),
		deactivateCh: make(chan *executor, 10),
		pending:      pending.New(),
		reports:      report.New(st.Actors(), unwaitedActivityType),
	}
	e, ok := f.GetOrCreate(unwaitedKey).(*executor)
	require.True(t, ok)

	received := time.Now().Add(-10 * time.Minute)
	ms := strconv.FormatInt(received.UnixMilli(), 10)
	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{
		MetadataTaskType:   {TaskTypeActivity},
		MetadataForwarded:  {forwardedValue},
		MetadataHandoffs:   {"1"},
		MetadataReceivedMs: {ms},
	}).WithData(resultOf("old copy")))
	require.NoError(t, err)
	reports := rowOf(t, e).Reports
	require.Len(t, reports, 1)
	assert.Equal(t, received.UnixMilli(), reports[0].SavedMs)

	e.halt(t.Context())
	require.Eventually(t, func() bool {
		lock.Lock()
		defer lock.Unlock()
		return len(handedOff) == 1
	}, 5*time.Second, 10*time.Millisecond)
	lock.Lock()
	defer lock.Unlock()
	assert.Equal(t, []string{ms}, handedOff[0].GetMetadata()[MetadataReceivedMs].GetValues())
	assert.Equal(t, []string{headerTrue}, handedOff[0].GetMetadata()[MetadataRowed].GetValues(), "a copy of a result written to its row")
	assert.Equal(t, resultOf("old copy"), handedOff[0].GetMessage().GetData().GetValue())
}

// A result received before the dispatch waiting here, by more than the clock
// skew allowed, as a copy handed off long after can be, is not given to its
// waiter, whose engine would take a result with no completion token for any
// dispatch: the row records it as a refusal with its receive time, which the
// dispatch skips, and no copy of it is kept. A result received since goes to
// the waiter.
func Test_complete_predatesDispatch(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	dispatched := time.Now()
	e.predatesDispatch = func(dispatch any, received time.Time) bool {
		return dispatch == "this dispatch" && received.Before(dispatched.Add(-time.Minute))
	}
	got := make(chan string, 2)
	t.Cleanup(e.pending.RegisterDispatchCallback(PendingKey(TaskTypeActivity, unwaitedKey), "this dispatch", func(r pending.Result) bool {
		got <- string(r.Data)
		return true
	}))

	received := dispatched.Add(-10 * time.Minute)
	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{
		MetadataTaskType:   {TaskTypeActivity},
		MetadataForwarded:  {forwardedValue},
		MetadataHandoffs:   {"1"},
		MetadataReceivedMs: {strconv.FormatInt(received.UnixMilli(), 10)},
	}).WithData(activityResult("", "earlier dispatch's")))
	require.NoError(t, err)
	assert.Empty(t, got, "not given to the waiter")
	row := rowOf(t, e)
	assert.Empty(t, row.Reports)
	require.Len(t, row.Refusals, 1)
	assert.Equal(t, received.UnixMilli(), row.Refusals[0].At.UnixMilli())
	assert.Empty(t, e.completeCh)

	completeActivity(t, e, string(activityResult("", "this dispatch's")))
	select {
	case data := <-got:
		assert.Equal(t, string(activityResult("", "this dispatch's")), data)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "a result received since the dispatch was not given to its waiter")
	}
}

// The age of a result is checked against the dispatch of the waiter that
// would get it: a later dispatch's waiter that registers while the check runs
// waits for the delivery, so the result, checked against the earlier
// dispatch, goes to the earlier one's waiter and not to the later one, whose
// engine would take it without a token.
func Test_complete_ageCheckedWithWaiter(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	key := PendingKey(TaskTypeActivity, unwaitedKey)
	var lock sync.Mutex
	got := map[string][]string{}
	record := func(who string) func(pending.Result) bool {
		return func(r pending.Result) bool {
			lock.Lock()
			defer lock.Unlock()
			if !r.Cancelled {
				got[who] = append(got[who], string(r.Data))
			}
			return true
		}
	}
	t.Cleanup(e.pending.RegisterDispatchCallback(key, "earlier", record("earlier")))

	starting := make(chan struct{})
	registered := make(chan struct{})
	var once sync.Once
	var asked []any
	e.predatesDispatch = func(dispatch any, _ time.Time) bool {
		asked = append(asked, dispatch)
		once.Do(func() {
			go func() {
				close(starting)
				t.Cleanup(e.pending.RegisterDispatchCallback(key, "later", record("later")))
				close(registered)
			}()
			<-starting
			select {
			case <-registered:
			case <-time.After(100 * time.Millisecond):
			}
		})
		return dispatch == "later"
	}

	completeActivity(t, e, "the earlier dispatch's")
	<-registered
	assert.Equal(t, []any{"earlier"}, asked)
	lock.Lock()
	defer lock.Unlock()
	assert.Equal(t, []string{"the earlier dispatch's"}, got["earlier"])
	assert.Empty(t, got["later"])
}

// A result for a key of the older "<instanceID>/<taskID>" form, which an
// owner of release 1.19 forwards there for a waiter of release 1.18, gets no
// report row, which nothing reads or deletes there: it is parked as before.
func Test_completeUnwaited_olderKeyFormParks(t *testing.T) {
	st := reporttest.New()
	f := &factory{
		actorType:    haltTestActorType,
		deactivateCh: make(chan *executor, 10),
		pending:      pending.New(),
		reports:      report.New(st.Actors(), unwaitedActivityType),
	}
	e, ok := f.GetOrCreate("wf/3").(*executor)
	require.True(t, ok)
	res, err := e.InvokeMethod(t.Context(), internalsv1pb.NewInternalInvokeRequest(MethodComplete).
		WithActor(haltTestActorType, "wf/3").
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{MetadataTaskType: {TaskTypeActivity}, MetadataForwarded: {forwardedValue}}).
		WithData([]byte("result")))
	require.NoError(t, err)
	assert.Empty(t, header(res, MetadataReportRow))
	assert.Nil(t, st.Raw(unwaitedActivityType, "wf/3", "report"))
	assert.Len(t, e.completeCh, 1)
}

// A handed-off copy of a result written to its row is only parked again on a
// daprd whose waiters read rows: it is neither given to the waiter here,
// which can be the next generation's dispatch of the key (whose engine takes
// a result with no completion token for any dispatch), nor written to the row
// again. On a daprd whose waiters read no rows, as release 1.19's, it goes to
// the waiter as before.
func Test_complete_rowedCopy(t *testing.T) {
	for name, readsRows := range map[string]bool{"waiters that read rows": true, "waiters that read no rows": false} {
		t.Run(name, func(t *testing.T) {
			e, _ := newUnwaitedExecutor(t)
			copied := resultOf("taken copy")
			if readsRows {
				e.predatesDispatch = func(any, time.Time) bool { return false }
			}
			got := make(chan string, 1)
			t.Cleanup(e.pending.RegisterDispatchCallback(PendingKey(TaskTypeActivity, unwaitedKey), "next generation", func(r pending.Result) bool {
				got <- string(r.Data)
				return true
			}))
			res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{
				MetadataTaskType:   {TaskTypeActivity},
				MetadataForwarded:  {forwardedValue},
				MetadataHandoffs:   {"1"},
				MetadataRowed:      {headerTrue},
				MetadataReceivedMs: {strconv.FormatInt(time.Now().UnixMilli(), 10)},
			}).WithData(copied))
			require.NoError(t, err)
			if !readsRows {
				select {
				case data := <-got:
					assert.Equal(t, string(copied), data)
				case <-time.After(5 * time.Second):
					require.FailNow(t, "the copy did not reach the waiter")
				}
				return
			}
			assert.Equal(t, headerTrue, header(res, MetadataReportRow))
			assert.Empty(t, got, "not given to the waiter")
			assert.Nil(t, rowOf(t, e), "not written to the row again")
			require.Len(t, e.completeCh, 1)
			assert.Equal(t, headerTrue, header(<-e.completeCh, MetadataRowed), "still marked for its next handoff")
		})
	}
}

// A handoff gives up on a failed call, so a handed-off result whose row write
// fails is parked all the same, as before report rows, for a waiter that
// takes parked results. Not being in a row, it is not marked rowed. A result
// that is not handed off fails the call instead, which its sender retries.
func Test_completeUnwaited_handoffParkedWhenRowFails(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	st.Fail = errors.New("store unavailable")
	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{
		MetadataTaskType:  {TaskTypeActivity},
		MetadataForwarded: {forwardedValue},
		MetadataHandoffs:  {"1"},
	}).WithData(resultOf("handed off")))
	require.NoError(t, err)
	require.Len(t, e.completeCh, 1)
	assert.Empty(t, header(<-e.completeCh, MetadataRowed))

	_, err = e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("from a worker")))
	require.Error(t, err)
	assert.Empty(t, e.completeCh)
}

// A result the waiter here rejected is written as a row after the actor's
// invocation ended. If the actor closed during the write, no nudge stream was
// told of it, so the call fails as closed, and its sender delivers it again
// to the key's current actor.
func Test_rejected_closedDuringWrite(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	t.Cleanup(e.pending.RegisterDispatchCallback(PendingKey(TaskTypeActivity, unwaitedKey), nil, func(pending.Result) bool { return false }))
	st.BeforeWrite = func() { e.deactivate(false) }
	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(resultOf("other dispatch")))
	require.Error(t, err)
	assert.True(t, targeterrors.IsClosed(err), err)
}

// A result that does not fit its row is answered as a row write, so that the
// worker is answered OK, and says that it was refused: its activity runs
// again.
func Test_completeUnwaited_refusedSaysSo(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	full := make([]report.Report, 0, 4)
	for i := range 4 {
		full = append(full, report.Report{Response: []byte{byte(i)}, SavedMs: time.Now().UnixMilli()})
	}
	st.Put(unwaitedActivityType, unwaitedKey, "report", report.Row{Reports: full})

	res := completeActivity(t, e, string(resultOf("does not fit")))
	assert.Equal(t, headerTrue, header(res, MetadataReportRow))
	assert.Equal(t, headerTrue, header(res, MetadataRefused))
}

// attachNudge attaches a nudge stream to e until the test ends or the returned
// func is called, and waits until it has. The stream's responses go to
// nudges, when it is not nil.
func attachNudge(t *testing.T, e *executor, nudges chan<- *internalsv1pb.InternalInvokeResponse) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	e.mu.Lock()
	want := e.nudgeWatchers + 1
	e.mu.Unlock()
	go func() {
		_ = e.InvokeStream(ctx, unwaitedReq(MethodWatchComplete, map[string][]string{
			MetadataTaskType: {TaskTypeActivity},
			MetadataNudge:    {headerTrue},
		}), func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
			if nudges != nil {
				nudges <- res
			}
			return false, nil
		})
	}()
	require.Eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.nudgeWatchers == want
	}, 5*time.Second, time.Millisecond)
	return func() {
		cancel()
		require.Eventually(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.nudgeWatchers == want-1
		}, 5*time.Second, time.Millisecond)
	}
}

// A result with no completion token is never written to a row: the row
// records a refusal with no token and no result, at the time the result was
// received, and the result is pushed, marked as such, to the nudge streams
// attached, after the refusal is written. A handed-off one is pushed to no
// stream. One the waiter here would reject is not written either.
func Test_completeTokenless(t *testing.T) {
	t.Run("pushed to the streams attached", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		nudges := make(chan *internalsv1pb.InternalInvokeResponse, 4)
		attachNudge(t, e, nudges)
		attachNudge(t, e, nudges)
		for range 2 {
			<-nudges
		}
		received := time.UnixMilli(time.Now().Add(-time.Second).UnixMilli())
		res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{
			MetadataTaskType:   {TaskTypeActivity},
			MetadataReceivedMs: {strconv.FormatInt(received.UnixMilli(), 10)},
		}).WithData(activityResult("", "result")))
		require.NoError(t, err)
		assert.Equal(t, headerTrue, header(res, MetadataReportRow))
		assert.Equal(t, headerTrue, header(res, MetadataTokenless))
		assert.Empty(t, header(res, MetadataRefused))

		row := rowOf(t, e)
		require.NotNil(t, row)
		assert.Empty(t, row.Reports, "never written")
		require.Len(t, row.Refusals, 1)
		assert.True(t, received.Equal(row.Refusals[0].At))
		assert.Empty(t, row.Refusals[0].Token)

		for range 2 {
			select {
			case n := <-nudges:
				assert.Equal(t, headerTrue, header(n, MetadataTokenless))
				assert.Equal(t, headerTrue, header(n, MetadataReportRow))
				assert.Equal(t, strconv.FormatInt(received.UnixMilli(), 10), header(n, MetadataSavedMs))
				assert.Equal(t, activityResult("", "result"), n.GetMessage().GetData().GetValue())
			case <-time.After(5 * time.Second):
				require.FailNow(t, "not pushed")
			}
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		assert.Empty(t, e.completeCh, "no copy kept with no watcher")
		assert.Empty(t, e.waiting)
	})

	t.Run("pushed after the refusal is written", func(t *testing.T) {
		e, st := newUnwaitedExecutor(t)
		nudges := make(chan *internalsv1pb.InternalInvokeResponse, 2)
		attachNudge(t, e, nudges)
		<-nudges
		st.BeforeWrite = func() {
			select {
			case n := <-nudges:
				assert.Fail(t, "pushed before the refusal was written", "%v", n)
			case <-time.After(100 * time.Millisecond):
			}
		}
		completeActivity(t, e, string(activityResult("", "result")))
		select {
		case <-nudges:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "not pushed")
		}
	})

	t.Run("no stream", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		res := completeActivity(t, e, string(activityResult("", "result")))
		assert.Equal(t, headerTrue, header(res, MetadataTokenless))
		row := rowOf(t, e)
		assert.Empty(t, row.Reports)
		assert.Len(t, row.Refusals, 1)
	})

	t.Run("refusal not written", func(t *testing.T) {
		e, st := newUnwaitedExecutor(t)
		nudges := make(chan *internalsv1pb.InternalInvokeResponse, 2)
		attachNudge(t, e, nudges)
		<-nudges
		st.Fail = errors.New("store down")
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(activityResult("", "result")))
		require.Error(t, err, "the sender retries")
		select {
		case n := <-nudges:
			assert.Equal(t, activityResult("", "result"), n.GetMessage().GetData().GetValue(), "pushed all the same")
		case <-time.After(5 * time.Second):
			require.FailNow(t, "not pushed")
		}
	})

	t.Run("handed off", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		nudges := make(chan *internalsv1pb.InternalInvokeResponse, 2)
		attachNudge(t, e, nudges)
		<-nudges
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{
			MetadataTaskType:   {TaskTypeActivity},
			MetadataForwarded:  {forwardedValue},
			MetadataHandoffs:   {"1"},
			MetadataReceivedMs: {strconv.FormatInt(time.Now().UnixMilli(), 10)},
		}).WithData(activityResult("", "handed off")))
		require.NoError(t, err)
		row := rowOf(t, e)
		assert.Empty(t, row.Reports)
		assert.Len(t, row.Refusals, 1)
		select {
		case n := <-nudges:
			require.FailNow(t, "a handed-off result was pushed", "%v", n)
		case <-time.After(200 * time.Millisecond):
		}
	})

	// One the waiter here did not take, as its wait settled, is only
	// recorded as a refusal, for a dispatch elsewhere whose result it was:
	// it is most likely a repeat of the result that waiter took.
	t.Run("only a refusal when rejected", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		nudges := make(chan *internalsv1pb.InternalInvokeResponse, 2)
		attachNudge(t, e, nudges)
		<-nudges
		res, err := e.rejected(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData(activityResult("", "rejected")))
		require.NoError(t, err)
		assert.Equal(t, headerTrue, header(res, MetadataReportRow))
		assert.Equal(t, headerTrue, header(res, MetadataTokenless))
		row := rowOf(t, e)
		require.NotNil(t, row)
		assert.Empty(t, row.Reports)
		assert.Len(t, row.Refusals, 1)
		select {
		case n := <-nudges:
			require.FailNow(t, "a rejected result was pushed", "%v", n)
		case <-time.After(200 * time.Millisecond):
		}
	})
}

// A copy of a result with no completion token is kept only for the result
// watcher of a daprd that predates report rows that waited as the result
// came, and goes as that watcher ends: such a watcher's engine takes it for
// whichever dispatch of the key it waits for, and the key's dispatcher may
// have taken the result from the row already. Copies with a token stay.
func Test_completeUnwaited_tokenlessCopy(t *testing.T) {
	t.Run("no watcher", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		res := completeActivity(t, e, string(activityResult("", "result")))
		assert.Equal(t, headerTrue, header(res, MetadataReportRow))
		assert.Empty(t, rowOf(t, e).Reports)
		e.mu.Lock()
		defer e.mu.Unlock()
		assert.Empty(t, e.completeCh)
		assert.Empty(t, e.waiting)
	})

	t.Run("for the watcher attached as it came, until it ends", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		got := make(chan []byte, 1)
		release := make(chan struct{})
		ended := make(chan error, 1)
		go func() {
			ended <- e.InvokeStream(t.Context(), unwaitedReq(MethodWatchComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}),
				func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
					got <- res.GetMessage().GetData().GetValue()
					<-release
					return true, nil
				})
		}()
		require.Eventually(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return len(e.watchLock) == 1
		}, 5*time.Second, time.Millisecond)

		completeActivity(t, e, string(activityResult("", "first")))
		select {
		case data := <-got:
			assert.Equal(t, activityResult("", "first"), data)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the watcher did not get the result")
		}
		completeActivity(t, e, string(resultOf("tokened")))
		completeActivity(t, e, string(activityResult("", "second")))
		e.mu.Lock()
		require.Len(t, e.completeCh, 1)
		require.Equal(t, []string{string(activityResult("", "second"))}, parkedData(e.waiting), "kept while its watcher holds on")
		e.mu.Unlock()

		close(release)
		require.NoError(t, <-ended)
		e.mu.Lock()
		defer e.mu.Unlock()
		assert.Empty(t, e.waiting, "the copy went with its watcher")
		require.Len(t, e.completeCh, 1)
		assert.Equal(t, resultOf("tokened"), (<-e.completeCh).GetMessage().GetData().GetValue())
	})

	t.Run("for a watcher that has just taken watchLock", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		e.watchLock <- struct{}{}
		completeActivity(t, e, string(activityResult("", "result")))
		e.mu.Lock()
		defer e.mu.Unlock()
		require.Len(t, e.completeCh, 1, "kept for the watcher that holds watchLock")
		assert.Equal(t, activityResult("", "result"), (<-e.completeCh).GetMessage().GetData().GetValue())
	})

	t.Run("not for a watcher when handed off", func(t *testing.T) {
		e, _ := newUnwaitedExecutor(t)
		e.watchLock <- struct{}{}
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{
			MetadataTaskType:   {TaskTypeActivity},
			MetadataForwarded:  {forwardedValue},
			MetadataHandoffs:   {"1"},
			MetadataReceivedMs: {strconv.FormatInt(time.Now().UnixMilli(), 10)},
		}).WithData(activityResult("", "handed off")))
		require.NoError(t, err)
		e.mu.Lock()
		defer e.mu.Unlock()
		assert.Empty(t, e.completeCh, "a handed-off result came long before, and waited for no watcher here")
		assert.Empty(t, e.waiting)
	})

	t.Run("not handed off", func(t *testing.T) {
		st := reporttest.New()
		var lock sync.Mutex
		var handedOff []string
		rf := routerfake.New().WithCallWithoutRetriesFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			lock.Lock()
			defer lock.Unlock()
			handedOff = append(handedOff, string(req.GetMessage().GetData().GetValue()))
			return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: int32(codes.OK)}}, nil
		})
		f := &factory{
			actorType:    haltTestActorType,
			actors:       actorsfake.New().WithRouter(func(context.Context) (router.Interface, error) { return rf, nil }),
			deactivateCh: make(chan *executor, 10),
			pending:      pending.New(),
			reports:      report.New(st.Actors(), unwaitedActivityType),
		}
		e, ok := f.GetOrCreate(unwaitedKey).(*executor)
		require.True(t, ok)

		got := make(chan struct{}, 1)
		release := make(chan struct{})
		go func() {
			_ = e.InvokeStream(t.Context(), unwaitedReq(MethodWatchComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}),
				func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
					got <- struct{}{}
					<-release
					return true, nil
				})
		}()
		require.Eventually(t, func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return len(e.watchLock) == 1
		}, 5*time.Second, time.Millisecond)
		completeActivity(t, e, string(resultOf("taken")))
		<-got
		completeActivity(t, e, string(activityResult("", "tokenless")))
		completeActivity(t, e, string(resultOf("tokened")))

		halted := make(chan struct{})
		go func() {
			e.halt(t.Context())
			close(halted)
		}()
		require.Eventually(t, e.closed.Load, 5*time.Second, time.Millisecond)
		close(release)
		select {
		case <-halted:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the halt did not end")
		}
		require.Eventually(t, func() bool {
			lock.Lock()
			defer lock.Unlock()
			return len(handedOff) > 0
		}, 5*time.Second, time.Millisecond)
		time.Sleep(100 * time.Millisecond)
		lock.Lock()
		defer lock.Unlock()
		assert.Equal(t, []string{string(resultOf("tokened"))}, handedOff)
	})
}
