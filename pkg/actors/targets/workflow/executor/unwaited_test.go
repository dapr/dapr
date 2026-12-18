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

	placementfake "github.com/dapr/dapr/pkg/actors/internal/placement/fake"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report/reporttest"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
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
		reports:      report.New(st.Actors(), unwaitedActivityType, 0),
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

	req := unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("result"))
	res, err := e.InvokeMethod(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, "false", header(res, MetadataDelivered))
	assert.Equal(t, headerTrue, header(res, MetadataReportRow))
	assert.Empty(t, header(res, MetadataSaved), "a row is not a save in the workflow")

	row := rowOf(t, e)
	require.NotNil(t, row)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, []byte("result"), row.Reports[0].Response)
	assert.Len(t, e.completeCh, 1)
}

// A result for a waiter registered here is delivered, and the answer says so.
func Test_complete_delivered(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	got := make(chan []byte, 1)
	defer e.pending.RegisterCallback(PendingKey(TaskTypeActivity, unwaitedKey), func(r pending.Result) { got <- r.Data })()

	req := unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("result"))
	res, err := e.InvokeMethod(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, headerTrue, header(res, MetadataDelivered))
	assert.Empty(t, header(res, MetadataReportRow))
	assert.Equal(t, []byte("result"), <-got)
	assert.Nil(t, rowOf(t, e))
}

// A failed row write fails the call, so the sender retries, and parks no
// copy.
func Test_completeUnwaited_writeFails(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	st.Fail = errors.New("store down")

	req := unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("result"))
	_, err := e.InvokeMethod(t.Context(), req)
	require.ErrorContains(t, err, "store down")
	assert.Empty(t, e.completeCh)
	assert.Len(t, e.deactivateCh, 1, "an idle actor asks to deactivate")
}

// A nudge stream gets every report written as a row for its key, with its
// save time, and holds no watch lock: the result is not parked for it.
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
		req := unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte(data))
		res, err := e.InvokeMethod(t.Context(), req)
		require.NoError(t, err)
		assert.Equal(t, headerTrue, header(res, MetadataReportRow))
		select {
		case n := <-nudges:
			assert.Equal(t, headerTrue, header(n, MetadataReportRow))
			assert.Equal(t, headerTrue, header(n, MetadataNudgeOpen))
			assert.Equal(t, []byte(data), n.GetMessage().GetData().GetValue())
			reports := rowOf(t, e).Reports
			assert.Equal(t, strconv.FormatInt(reports[len(reports)-1].SavedMs, 10), header(n, MetadataSavedMs))
		case <-time.After(5 * time.Second):
			require.FailNow(t, "no nudge")
		}
	}
	assert.Empty(t, e.completeCh, "nothing is parked while a nudge stream is attached")
	reports := rowOf(t, e).Reports
	require.Len(t, reports, 2)
	assert.Equal(t, []byte("two"), reports[1].Response)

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
		res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte(data)))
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
	assert.Equal(t, []byte("first"), first.GetMessage().GetData().GetValue())

	require.Eventually(t, func() bool { return len(e.completeCh) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []byte("second"), (<-e.completeCh).GetMessage().GetData().GetValue())
}

func completeActivity(t *testing.T, e *executor, data string) *internalsv1pb.InternalInvokeResponse {
	t.Helper()
	res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte(data)))
	require.NoError(t, err)
	return res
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
	completeActivity(t, e, "first")
	completeActivity(t, e, "second")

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
	assert.Equal(t, []byte("second"), (<-e.completeCh).GetMessage().GetData().GetValue())
}

// A halt hands off a copy that waits for the slot with the one parked.
func Test_completeUnwaited_haltHandsOffWaitingCopy(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	completeActivity(t, e, "first")
	completeActivity(t, e, "second")

	parked, _ := e.deactivate(false)
	assert.Equal(t, []string{"first", "second"}, parkedData(parked))
}

// A halt that closes the actor while a result's row is written hands off
// what was parked without that result's copy. The call then fails, as for
// any completion that reaches a closed actor, so that its sender delivers it
// again to the key's current actor.
func Test_completeUnwaited_closedDuringWrite(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	written := make(chan struct{}, 1)
	release := make(chan struct{})
	e.reports = report.New(reporttest.HeldActors(st, written, release), unwaitedActivityType, 0)

	done := make(chan error, 1)
	go func() {
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("result")))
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

// A copy parked with no nudge stream stays, however long, for the waiter of
// a daprd that predates report rows, which takes it on a watch stream or from
// the handoff when the key moves back to it. It goes when a nudge stream
// attaches, whose dispatcher reads the row, and no such daprd watched within
// legacyWatchWindow.
func Test_completeUnwaited_copyKeptUntilNudge(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	e.legacyWatchWindow = 50 * time.Millisecond
	completeActivity(t, e, "result")
	require.Len(t, e.completeCh, 1)

	time.Sleep(200 * time.Millisecond)
	e.mu.Lock()
	kept := len(e.completeCh)
	e.mu.Unlock()
	require.Equal(t, 1, kept, "the copy stays with no nudge stream")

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
		return e.nudgeWatchers == 1 && len(e.completeCh) == 0
	}, 5*time.Second, time.Millisecond, "dropped as a nudge stream attaches")
	assert.Len(t, rowOf(t, e).Reports, 1)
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
		}), func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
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
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte(data)))
		require.NoError(t, err)
	}
	complete("one")
	<-sending
	complete("two")
	close(release)
	require.Eventually(t, func() bool { return len(nudges) == 2 }, 5*time.Second, 10*time.Millisecond)
}

// A row write that the state store holds up ends when the actor closes, so a
// halt does not wait for it; the call fails and is forwarded again.
func Test_completeUnwaited_writeEndsOnClose(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	blocked := make(chan struct{})
	e.reports = report.New(reporttest.BlockingActors(st, blocked), unwaitedActivityType, 0)

	done := make(chan error, 1)
	go func() {
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("x")))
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
	defer e.pending.RegisterCheckedCallback(PendingKey(TaskTypeActivity, unwaitedKey), func(pending.Result) bool { return false })()

	res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("other dispatch")))
	require.NoError(t, err)
	assert.Equal(t, "false", header(res, MetadataDelivered))
	assert.Equal(t, headerTrue, header(res, MetadataReportRow))
	reports := rowOf(t, e).Reports
	require.Len(t, reports, 1)
	assert.Equal(t, []byte("other dispatch"), reports[0].Response)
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

	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("result")))
	require.NoError(t, err)
	assert.Equal(t, int32(codes.NotFound), claim().GetStatus().GetCode())
	assert.Len(t, e.completeCh, 1, "the copy stays for an older watcher")
}

// A result the waiter here rejects is written as a row before the actor asks
// to deactivate: an actor that deactivates while the write is in flight must
// not cut it short, or the sender's retry finds the same order again.
func Test_complete_rejectedWrittenBeforeDeactivation(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	e.reports = report.New(reporttest.SlowActors(st, 200*time.Millisecond), unwaitedActivityType, 0)
	defer e.pending.RegisterCheckedCallback(PendingKey(TaskTypeActivity, unwaitedKey), func(pending.Result) bool { return false })()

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

	res, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("other dispatch")))
	require.NoError(t, err)
	assert.Equal(t, headerTrue, header(res, MetadataReportRow))
	row, _, err := report.New(st.Actors(), unwaitedActivityType, 0).Load(t.Context(), unwaitedKey)
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Equal(t, []byte("other dispatch"), row.Reports[0].Response)
}

// A claim that comes while a result with no waiter is being written does not
// get the actor deactivated under the write: the actor is not idle while a
// row write is in flight, and a deactivation asked for earlier waits.
func Test_completeUnwaited_writeNotCutByIdleDeactivation(t *testing.T) {
	e, st := newUnwaitedExecutor(t)
	e.reports = report.New(reporttest.SlowActors(st, 200*time.Millisecond), unwaitedActivityType, 0)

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
		_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("result")))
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
	row, _, err := report.New(st.Actors(), unwaitedActivityType, 0).Load(t.Context(), unwaitedKey)
	require.NoError(t, err)
	require.NotNil(t, row)
}

// A nudge stream that attaches after a row was written in the actor's
// activation gets that report at once: the report can reach the owner just
// before the dispatcher's stream does.
func Test_watchNudge_attachAfterWrite(t *testing.T) {
	e, _ := newUnwaitedExecutor(t)
	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("early")))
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
	for _, want := range []string{"", "early"} {
		select {
		case n := <-nudges:
			assert.Equal(t, headerTrue, header(n, MetadataNudgeOpen))
			if want == "" {
				assert.Empty(t, header(n, MetadataReportRow), "every attach first says it is open")
			} else {
				assert.Equal(t, []byte(want), n.GetMessage().GetData().GetValue())
			}
		case <-time.After(5 * time.Second):
			require.FailNow(t, "a stream attaching after the write got nothing")
		}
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

	_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("result")))
	require.NoError(t, err)
	select {
	case data := <-watched:
		assert.Equal(t, []byte("result"), data)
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

// With only a nudge stream attached, a copy is still parked when the watch
// stream of a daprd that predates report rows attached within the copy's
// lifetime: such a stream attaches again every moment while it waits. With
// none seen, no copy is parked.
func Test_completeUnwaited_copyForRecentOlderWatcher(t *testing.T) {
	for name, tc := range map[string]struct {
		watched time.Time
		parked  bool
	}{
		"older watcher between watches": {watched: time.Now().Add(-100 * time.Millisecond), parked: true},
		"no older watcher":              {parked: false},
	} {
		t.Run(name, func(t *testing.T) {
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
			e.mu.Lock()
			e.watchedAt = tc.watched
			e.mu.Unlock()

			_, err := e.InvokeMethod(t.Context(), unwaitedReq(MethodComplete, map[string][]string{MetadataTaskType: {TaskTypeActivity}}).WithData([]byte("result")))
			require.NoError(t, err)
			e.mu.Lock()
			defer e.mu.Unlock()
			assert.Equal(t, tc.parked, len(e.completeCh) == 1)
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

	res := completeActivity(t, e, string(make([]byte, 100*1024)))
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
