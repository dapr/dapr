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

package actors

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report/reporttest"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

const (
	orphanTestExecutorType = "dapr.internal.default.app.executor"
	orphanTestActivityType = "dapr.internal.default.app.activity"
)

type orphanTest struct {
	o       *orphans
	st      *reporttest.State
	reports *report.Store
	pending *pending.Pending

	lock    sync.Mutex
	clock   time.Time
	claimed []byte
	// claimAborted answers the next claim with a parked cancellation.
	claimAborted bool
	claims       int
	calls        []string
	// taken holds the Taken calls made.
	taken []*internalsv1pb.InternalInvokeRequest
	// streams counts the nudge streams opened; stream, when set, serves
	// them.
	streams int
	stream  func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error
}

func newOrphanTest(t *testing.T) *orphanTest {
	t.Helper()
	ot := &orphanTest{st: reporttest.New(), pending: pending.New(), clock: time.Now()}
	rf := routerfake.New().
		WithCallFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			ot.lock.Lock()
			defer ot.lock.Unlock()
			ot.calls = append(ot.calls, req.GetMessage().GetMethod())
			if req.GetMessage().GetMethod() == executor.MethodTaken {
				ot.taken = append(ot.taken, req)
			}
			if req.GetMessage().GetMethod() != executor.MethodClaim {
				return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: int32(codes.OK)}}, nil
			}
			ot.claims++
			if ot.claimAborted {
				ot.claimAborted = false
				return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: int32(codes.Aborted)}}, nil
			}
			if ot.claimed == nil {
				return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: int32(codes.NotFound)}}, nil
			}
			data := ot.claimed
			ot.claimed = nil
			res := &internalsv1pb.InternalInvokeResponse{
				Status:  &internalsv1pb.Status{Code: int32(codes.OK)},
				Message: &commonv1pb.InvokeResponse{Data: &anypb.Any{Value: data}},
			}
			return res, nil
		}).
		WithCallStreamFn(func(ctx context.Context, _ *internalsv1pb.InternalInvokeRequest, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
			ot.lock.Lock()
			ot.streams++
			stream := ot.stream
			ot.lock.Unlock()
			if stream != nil {
				return stream(ctx, cb)
			}
			<-ctx.Done()
			return ctx.Err()
		})
	af := ot.st.Actors().WithRouter(func(context.Context) (router.Interface, error) { return rf, nil })
	ot.reports = report.New(af, orphanTestActivityType, 0)
	ot.o = newOrphans(af, orphanTestExecutorType, ot.pending, ot.reports)
	ot.o.now = func() time.Time {
		ot.lock.Lock()
		defer ot.lock.Unlock()
		return ot.clock
	}
	return ot
}

func (ot *orphanTest) advance(d time.Duration) {
	ot.lock.Lock()
	ot.clock = ot.clock.Add(d)
	ot.lock.Unlock()
}

func orphanWorkItem(instanceID string, taskID int32) *backend.ActivityWorkItem {
	return &backend.ActivityWorkItem{
		InstanceID: api.InstanceID(instanceID),
		NewEvent: &protos.HistoryEvent{
			EventId:   taskID,
			EventType: &protos.HistoryEvent_TaskScheduled{TaskScheduled: &protos.TaskScheduledEvent{Name: "act"}},
		},
	}
}

// reportOf returns the ActivityResponse bytes of a report of wi's task with
// output out.
func reportOf(wi *backend.ActivityWorkItem, out string) []byte {
	b, _ := proto.Marshal(&protos.ActivityResponse{
		InstanceId: string(wi.InstanceID),
		TaskId:     wi.NewEvent.GetEventId(),
		Result:     wrapperspb.String(out),
	})
	return b
}

// register registers a waiter for wi that takes a delivery when accept says
// so, and then untracks wi, the way the engine and CompleteActivityWorkItem do
// on the delivering goroutine.
func (ot *orphanTest) register(t *testing.T, wi *backend.ActivityWorkItem, accept func(*protos.ActivityResponse) bool) *[]string {
	t.Helper()
	var got []string
	dereg := ot.pending.RegisterCheckedCallback(executor.PendingKey(executor.TaskTypeActivity, orphanKey(wi)), func(r pending.Result) bool {
		var resp protos.ActivityResponse
		require.NoError(t, proto.Unmarshal(r.Data, &resp))
		got = append(got, resp.GetResult().GetValue())
		if !accept(&resp) {
			return false
		}
		ot.o.untrack(wi)
		return true
	})
	t.Cleanup(dereg)
	return &got
}

func (ot *orphanTest) checkDue(t *testing.T) int {
	t.Helper()
	due := ot.o.due()
	for _, item := range due {
		ot.o.check(t.Context(), item)
	}
	return len(due)
}

func (ot *orphanTest) rowOutputs(t *testing.T, wi *backend.ActivityWorkItem) []string {
	t.Helper()
	row, _, err := ot.reports.Load(t.Context(), orphanKey(wi))
	require.NoError(t, err)
	if row == nil {
		return nil
	}
	var outs []string
	for _, r := range row.Reports {
		var resp protos.ActivityResponse
		require.NoError(t, proto.Unmarshal(r.Response, &resp))
		outs = append(outs, resp.GetResult().GetValue())
	}
	return outs
}

func always(*protos.ActivityResponse) bool { return true }

func only(out string) func(*protos.ActivityResponse) bool {
	return func(r *protos.ActivityResponse) bool { return r.GetResult().GetValue() == out }
}

func TestOrphans_rowTakenAndRemoved(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	got := ot.register(t, wi, always)
	key := orphanKey(wi)

	ot.o.markOrphaned(key)
	assert.Zero(t, ot.checkDue(t), "first check is a second after the orphan mark")

	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "result")))
	ot.advance(orphanFirstCheck)
	assert.Equal(t, 1, ot.checkDue(t))

	assert.Equal(t, []string{"result"}, *got)
	assert.Empty(t, ot.rowOutputs(t, wi), "the row held only the taken report")
	assert.False(t, ot.o.tracked(&orphanItem{key: key}))
}

// A taken report is the only one removed: another dispatch's stays.
func TestOrphans_takenRemovesOnlyItsReport(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	got := ot.register(t, wi, only("mine"))
	key := orphanKey(wi)
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "mine")))
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "another dispatch's")))

	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)

	assert.Equal(t, []string{"another dispatch's", "mine"}, *got)
	assert.Equal(t, []string{"another dispatch's"}, ot.rowOutputs(t, wi))
}

// A report the engine rejects, as another dispatch's result, stays for its own
// dispatch.
func TestOrphans_rowNotTakenIsKept(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	got := ot.register(t, wi, func(*protos.ActivityResponse) bool { return false })
	key := orphanKey(wi)
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "other dispatch")))

	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)

	assert.Len(t, *got, 1)
	assert.Equal(t, []string{"other dispatch"}, ot.rowOutputs(t, wi))
}

// A dispatch that settles another way while its check delivers a report the
// engine rejects leaves the row alone: the report can be the current
// dispatch's elsewhere.
func TestOrphans_settledWhileRejectedLeavesRow(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	key := orphanKey(wi)
	// The report is rejected, and the dispatch settles another way at the
	// same time, as by a result reported straight to its daprd.
	dereg := ot.pending.RegisterCheckedCallback(executor.PendingKey(executor.TaskTypeActivity, key), func(pending.Result) bool {
		ot.o.untrack(wi)
		return false
	})
	t.Cleanup(dereg)
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "current dispatch elsewhere")))

	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)

	assert.Equal(t, []string{"current dispatch elsewhere"}, ot.rowOutputs(t, wi))
}

// The check of a dispatch that a newer dispatch of the key replaced after the
// check was taken due delivers nothing and changes no row.
func TestOrphans_supersededCheckLeavesRow(t *testing.T) {
	ot := newOrphanTest(t)
	stale, current := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
	ot.o.track(stale)
	key := orphanKey(stale)
	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	due := ot.o.due()
	require.Len(t, due, 1)

	ot.o.track(current)
	got := ot.register(t, current, func(*protos.ActivityResponse) bool { return false })
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(current, "current")))
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(current, "late stale")))

	ot.o.check(t.Context(), due[0])

	assert.Empty(t, *got)
	assert.Equal(t, []string{"current", "late stale"}, ot.rowOutputs(t, current))
}

// A report saved well before the dispatch is an earlier dispatch's: not
// delivered, and pruned from the row.
func TestOrphans_earlierReportsPruned(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.st.Put(orphanTestActivityType, key, "report", report.Row{Reports: []report.Report{{Response: reportOf(wi, "old"), SavedMs: ot.clock.Add(-time.Hour).UnixMilli()}}})
	ot.o.track(wi)
	got := ot.register(t, wi, always)

	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)

	assert.Empty(t, *got)
	assert.Empty(t, ot.rowOutputs(t, wi), "pruned: it is an earlier dispatch's")
}

// Without a row, a result parked by a daprd that predates rows is claimed.
func TestOrphans_claimsParkedResult(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	got := ot.register(t, wi, always)
	ot.claimed = reportOf(wi, "parked")

	ot.o.markOrphaned(orphanKey(wi))
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)

	assert.Equal(t, []string{"parked"}, *got)
}

// Checks of an orphan double up to orphanMaxInterval; a waiter never seen
// orphaned is swept once it is sweepAge old; a nudge brings a check forward.
func TestOrphans_schedule(t *testing.T) {
	ot := newOrphanTest(t)
	orphan := orphanWorkItem("wf1", 1)
	quiet := orphanWorkItem("wf1", 2)
	ot.o.track(orphan)
	ot.o.track(quiet)
	ot.o.markOrphaned(orphanKey(orphan))

	gaps := make([]time.Duration, 0, 8)
	last := ot.clock
	for range 8 {
		for ot.checkDue(t) == 0 {
			ot.advance(100 * time.Millisecond)
		}
		gaps = append(gaps, ot.clock.Sub(last).Round(time.Second))
		last = ot.clock
	}
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second}, gaps)

	ot.o.lock.Lock()
	item := ot.o.items[orphanKey(orphan)]
	ot.o.lock.Unlock()
	ot.o.checkSoon(item)
	assert.Equal(t, 1, ot.checkDue(t))

	ot.advance(sweepAge)
	n := ot.checkDue(t)
	assert.Equal(t, 2, n, "the quiet waiter is swept once it is old")
}

func TestOrphans_scanAndHaltAll(t *testing.T) {
	ot := newOrphanTest(t)
	a, b := orphanWorkItem("wf1", 1), orphanWorkItem("wf1", 2)
	ot.o.track(a)
	ot.o.track(b)

	ot.o.scan(func(req *actorsapi.LookupActorRequest) bool {
		assert.Equal(t, orphanTestExecutorType, req.ActorType)
		return req.ActorID == common.ActivityActorID("wf1", 1)
	})
	ot.o.lock.Lock()
	assert.False(t, ot.o.items[orphanKey(a)].orphaned)
	assert.True(t, ot.o.items[orphanKey(b)].orphaned)
	ot.o.lock.Unlock()

	ot.o.markAllOrphaned()
	ot.o.lock.Lock()
	assert.True(t, ot.o.items[orphanKey(a)].orphaned)
	ot.o.lock.Unlock()
}

// A newer dispatch of the same key replaces the older one, whose untrack then
// does nothing.
func TestOrphans_trackReplaces(t *testing.T) {
	ot := newOrphanTest(t)
	older, newer := orphanWorkItem("wf1", 1), orphanWorkItem("wf1", 1)
	ot.o.track(older)
	ot.o.track(newer)
	ot.o.untrack(older)
	ot.o.lock.Lock()
	defer ot.o.lock.Unlock()
	require.Contains(t, ot.o.items, orphanKey(newer))
	assert.Same(t, newer, ot.o.items[orphanKey(newer)].wi)
}

// A nudge stream opens with an orphan's first check, and stops on untrack.
func TestOrphans_nudgeLifetime(t *testing.T) {
	ot := newOrphanTest(t)
	ot.startRun(t)
	wi := orphanWorkItem("wf1", 1)
	ot.o.track(wi)
	ot.o.markOrphaned(orphanKey(wi))

	ot.o.lock.Lock()
	assert.NotNil(t, ot.o.items[orphanKey(wi)].stopNudge, "a waiter orphaned at registration opens its stream at once")
	ot.o.lock.Unlock()
	require.Eventually(t, func() bool { return ot.streamsOpened() == 1 }, 5*time.Second, time.Millisecond)
	ot.o.untrack(wi)
	ot.o.lock.Lock()
	defer ot.o.lock.Unlock()
	assert.Empty(t, ot.o.items)
}

func (ot *orphanTest) startRun(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go ot.o.run(ctx)
	require.Eventually(t, func() bool {
		ot.o.lock.Lock()
		defer ot.o.lock.Unlock()
		return ot.o.runCtx != nil
	}, 5*time.Second, time.Millisecond)
}

func (ot *orphanTest) streamsOpened() int {
	ot.lock.Lock()
	defer ot.lock.Unlock()
	return ot.streams
}

// A report the owner pushes on the nudge stream is delivered at once, with no
// check and no row read, and removed from its row once taken; the other
// reports in the row stay.
func TestOrphans_nudgeDelivers(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	require.NoError(t, ot.reports.Save(t.Context(), key, []byte("another dispatch's")))
	r, err := ot.reports.SaveReport(t.Context(), key, reportOf(wi, "result"), time.Now())
	require.NoError(t, err)

	ot.lock.Lock()
	ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
		if _, cerr := cb(nudgeOf(r)); cerr != nil {
			return cerr
		}
		<-ctx.Done()
		return ctx.Err()
	}
	ot.lock.Unlock()

	got := make(chan string, 1)
	ot.o.track(wi)
	t.Cleanup(ot.pending.RegisterCheckedCallback(executor.PendingKey(executor.TaskTypeActivity, key), func(res pending.Result) bool {
		var resp protos.ActivityResponse
		if proto.Unmarshal(res.Data, &resp) != nil {
			return false
		}
		ot.o.untrack(wi)
		got <- resp.GetResult().GetValue()
		return true
	}))
	ot.startRun(t)
	ot.o.markOrphaned(key)

	select {
	case v := <-got:
		assert.Equal(t, "result", v)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the pushed report was not delivered")
	}
	assert.Empty(t, ot.callsMade(), "no claim")
	require.Eventually(t, func() bool {
		row, _, lerr := ot.reports.Load(t.Context(), key)
		return lerr == nil && row != nil && len(row.Reports) == 1
	}, 5*time.Second, 10*time.Millisecond)
	row, _, err := ot.reports.Load(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, []byte("another dispatch's"), row.Reports[0].Response)
}

// A pushed report the waiter does not take has the row read at once.
func TestOrphans_nudgeNotTakenChecksSoon(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	ot.register(t, wi, only("other"))
	item := ot.o.items[key]
	ot.o.lock.Lock()
	ot.o.runCtx = t.Context()
	ot.o.lock.Unlock()

	ot.o.nudged(item, nudgeOf(report.Report{Response: reportOf(wi, "stale"), SavedMs: ot.clock.UnixMilli()}))
	ot.o.lock.Lock()
	defer ot.o.lock.Unlock()
	assert.Equal(t, ot.clock, item.next, "checked at once")
}

func nudgeOf(r report.Report) *internalsv1pb.InternalInvokeResponse {
	return &internalsv1pb.InternalInvokeResponse{
		Status: &internalsv1pb.Status{Code: int32(codes.OK)},
		Headers: map[string]*internalsv1pb.ListStringValue{
			executor.MetadataReportRow: {Values: []string{"true"}},
			executor.MetadataSavedMs:   {Values: []string{strconv.FormatInt(r.SavedMs, 10)}},
		},
		Message: &commonv1pb.InvokeResponse{Data: &anypb.Any{Value: r.Response}},
	}
}

// A late report from a superseded dispatch after the genuine one: the waiter
// takes its own, and the stale one stays for its dispatch.
func TestOrphans_genuineBeforeLateStale(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	got := ot.register(t, wi, only("genuine"))
	key := orphanKey(wi)
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "genuine")))
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "stale")))

	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)

	assert.Equal(t, []string{"stale", "genuine"}, *got)
	assert.Equal(t, []string{"stale"}, ot.rowOutputs(t, wi))
}

// A purge deletes a row whose reports all predate it, and keeps one with a
// report saved after it, as an instance created again under the ID writes.
func TestPurgeReportRows(t *testing.T) {
	ot := newOrphanTest(t)
	purges := newRowPurges(ot.reports, func(context.Context, string) (bool, error) { return true, nil })
	require.NotNil(t, purges)
	purges.recheckAfter = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go purges.run(ctx)

	old, recreated, skewed := orphanWorkItem("wf1", 0), orphanWorkItem("wf1", 1), orphanWorkItem("wf1", 2)
	purgedAt := time.Now()
	ot.st.Put(orphanTestActivityType, orphanKey(old), "report", report.Row{Reports: []report.Report{{Response: reportOf(old, "x"), SavedMs: purgedAt.Add(-time.Minute).UnixMilli()}}})
	ot.st.Put(orphanTestActivityType, orphanKey(recreated), "report", report.Row{Reports: []report.Report{{Response: reportOf(recreated, "y"), SavedMs: purgedAt.Add(time.Second).UnixMilli()}}})
	// Saved after the purge by a daprd whose clock is behind.
	ot.st.Put(orphanTestActivityType, orphanKey(skewed), "report", report.Row{Reports: []report.Report{{Response: reportOf(skewed, "z"), SavedMs: purgedAt.Add(-5 * time.Second).UnixMilli()}}})

	purges.add("wf1", []int32{0, 1, 2}, purgedAt)
	require.Eventually(t, func() bool {
		return ot.st.Raw(orphanTestActivityType, orphanKey(old), "report") == nil
	}, 5*time.Second, 10*time.Millisecond)
	// Read again after the clock skew: the instance exists again, so they stay.
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, []string{"y"}, ot.rowOutputs(t, recreated))
	assert.Equal(t, []string{"z"}, ot.rowOutputs(t, skewed))

	assert.Nil(t, newRowPurges(report.New(ot.st.Actors(), orphanTestActivityType, time.Hour), nil), "rows that expire need no purge")
	assert.Nil(t, (*rowPurges)(nil).purgeFunc())
}

// A row with a report saved near the purge, as a duplicate of the last
// result can leave when the instance is purged at once, is read again once
// the clock skew has passed, and deleted then if the instance has not been
// created again.
func TestPurgeReportRows_recentRechecked(t *testing.T) {
	ot := newOrphanTest(t)
	var lock sync.Mutex
	created := map[string]bool{"wf2": true}
	purges := newRowPurges(ot.reports, func(_ context.Context, id string) (bool, error) {
		lock.Lock()
		defer lock.Unlock()
		return created[id], nil
	})
	purges.recheckAfter = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go purges.run(ctx)

	gone, again := orphanWorkItem("wf1", 0), orphanWorkItem("wf2", 0)
	purgedAt := time.Now()
	ot.st.Put(orphanTestActivityType, orphanKey(gone), "report", report.Row{Reports: []report.Report{{Response: reportOf(gone, "x"), SavedMs: purgedAt.Add(-time.Second).UnixMilli()}}})
	ot.st.Put(orphanTestActivityType, orphanKey(again), "report", report.Row{Reports: []report.Report{{Response: reportOf(again, "y"), SavedMs: purgedAt.Add(-time.Second).UnixMilli()}}})

	purges.add("wf1", []int32{0}, purgedAt)
	purges.add("wf2", []int32{0}, purgedAt)
	require.Eventually(t, func() bool {
		return ot.st.Raw(orphanTestActivityType, orphanKey(gone), "report") == nil
	}, 5*time.Second, 10*time.Millisecond, "the row of an instance still purged is deleted")
	assert.Equal(t, []string{"y"}, ot.rowOutputs(t, again), "the row of an instance created again stays")
}

// A row whose reports predate the purge but whose refusal is recent, as a full
// row leaves for a report of an instance created again since, is read again
// later, as a row with a recent report is, and kept while the instance
// exists: deleting it would lose the refusal that fails that dispatch's wait.
func TestPurgeReportRows_recentRefusalRechecked(t *testing.T) {
	ot := newOrphanTest(t)
	var checks atomic.Int32
	purges := newRowPurges(ot.reports, func(context.Context, string) (bool, error) {
		checks.Add(1)
		return true, nil
	})
	purges.recheckAfter = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go purges.run(ctx)

	wi := orphanWorkItem("wf1", 0)
	purgedAt := time.Now()
	ot.st.Put(orphanTestActivityType, orphanKey(wi), "report", report.Row{
		Reports:  []report.Report{{Response: reportOf(wi, "earlier"), SavedMs: purgedAt.Add(-time.Hour).UnixMilli()}},
		Refusals: []report.Refusal{{At: purgedAt.Add(time.Second), Token: "t1"}},
	})
	purges.add("wf1", []int32{0}, purgedAt)
	require.Eventually(t, func() bool { return checks.Load() > 0 }, 5*time.Second, 10*time.Millisecond, "the row is not read again")
	assert.NotNil(t, ot.st.Raw(orphanTestActivityType, orphanKey(wi), "report"), "the row with a recent refusal is kept")
}

// A recheck whose instance check fails reads the row again later, rather than
// leave it for good.
func TestPurgeReportRows_recheckAfterError(t *testing.T) {
	ot := newOrphanTest(t)
	var lock sync.Mutex
	var checks int
	purges := newRowPurges(ot.reports, func(context.Context, string) (bool, error) {
		lock.Lock()
		defer lock.Unlock()
		checks++
		if checks == 1 {
			return false, errors.New("state store unavailable")
		}
		return false, nil
	})
	purges.recheckAfter = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go purges.run(ctx)

	wi := orphanWorkItem("wf1", 0)
	purgedAt := time.Now()
	ot.st.Put(orphanTestActivityType, orphanKey(wi), "report", report.Row{Reports: []report.Report{{Response: reportOf(wi, "x"), SavedMs: purgedAt.Add(-time.Second).UnixMilli()}}})
	purges.add("wf1", []int32{0}, purgedAt)
	require.Eventually(t, func() bool {
		return ot.st.Raw(orphanTestActivityType, orphanKey(wi), "report") == nil
	}, 5*time.Second, 10*time.Millisecond, "deleted on the read after the failed check")
	lock.Lock()
	defer lock.Unlock()
	assert.Equal(t, 2, checks)
}

// Purges wait in a bounded queue for the one worker, without blocking the
// purge: one beyond the bound leaves its rows.
func TestRowPurgesBounded(t *testing.T) {
	ot := newOrphanTest(t)
	purges := newRowPurges(ot.reports, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range rowPurgeQueue + 10 {
			purges.add("wf", []int32{0}, time.Now())
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "a purge blocked on a full queue")
	}
	assert.Len(t, purges.queue, rowPurgeQueue)
}

// A delivery is taken only when the key's work item completes while it runs;
// a completion outside a delivery marks nothing.
func TestCheckDelivery(t *testing.T) {
	a := newActivityExecutions()
	assert.False(t, a.checkDelivery("k", func() {}))
	assert.True(t, a.checkDelivery("k", func() { a.taken("k") }))
	assert.False(t, a.checkDelivery("k", func() { a.taken("other") }))
	a.taken("k")
	assert.False(t, a.checkDelivery("k", func() {}))
}

func (ot *orphanTest) callsMade() []string {
	ot.lock.Lock()
	defer ot.lock.Unlock()
	return slices.Clone(ot.calls)
}

// After taking a report from its row, the check calls nothing more.
func TestOrphans_noClaimAfterTake(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	ot.register(t, wi, always)
	key := orphanKey(wi)
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "result")))

	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)

	assert.Empty(t, ot.callsMade())
}

// A result claimed from an owner that predates report rows and not taken here
// is given back to it, for its own waiter; so is a parked cancellation it
// hands over. One from an owner of this version is in a row too, and dropped.
func TestOrphans_givesBackWhatIsNotItsOwn(t *testing.T) {
	for name, tc := range map[string]struct {
		aborted, rowed bool
		want           []string
	}{
		"older owner's result": {want: []string{executor.MethodClaim, executor.MethodComplete}},
		"older owner's cancel": {aborted: true, want: []string{executor.MethodClaim, executor.MethodCancel}},
	} {
		t.Run(name, func(t *testing.T) {
			ot := newOrphanTest(t)
			wi := orphanWorkItem("wf1", 3)
			ot.o.track(wi)
			ot.register(t, wi, func(*protos.ActivityResponse) bool { return false })
			ot.claimed = reportOf(wi, "another dispatch")
			ot.claimAborted = tc.aborted

			ot.o.markOrphaned(orphanKey(wi))
			ot.advance(orphanFirstCheck)
			ot.checkDue(t)

			assert.Equal(t, tc.want, ot.callsMade())
		})
	}
}

// Waiters orphaned together (HaltAll) all get a nudge stream, with no cap,
// opened at haltNudgePace rather than at once.
func TestOrphans_haltStreamsPaced(t *testing.T) {
	ot := newOrphanTest(t)
	ot.startRun(t)
	const n = 300
	for i := range n {
		ot.o.track(orphanWorkItem("wf1", int32(i)))
	}
	start := time.Now()
	ot.o.markAllOrphaned()
	require.Eventually(t, func() bool { return ot.streamsOpened() == n }, 10*time.Second, time.Millisecond)
	assert.GreaterOrEqual(t, time.Since(start), (n-1)*haltNudgePace)
}

// A daprd that gave a cancellation back to an owner that predates report rows
// holds off claiming from that owner, which hands the same one over first
// until its own waiter takes it, with a hold that doubles.
func TestOrphans_holdsAfterGiveBack(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	ot.register(t, wi, always)
	key := orphanKey(wi)
	ot.o.markOrphaned(key)

	checkAt := func(d time.Duration) {
		ot.advance(d)
		ot.checkDue(t)
	}
	ot.lock.Lock()
	ot.claimAborted = true
	ot.lock.Unlock()
	checkAt(orphanFirstCheck)
	assert.Equal(t, []string{executor.MethodClaim, executor.MethodCancel}, ot.callsMade())

	// Checks go on reading the row, but claim nothing during the hold.
	ot.lock.Lock()
	ot.claimAborted = true
	ot.lock.Unlock()
	for range 3 {
		checkAt(5 * time.Second)
	}
	assert.Equal(t, []string{executor.MethodClaim, executor.MethodCancel}, ot.callsMade())

	// After the hold, it claims once more, gives back again, and holds for
	// twice as long.
	ot.advance(legacyHoldMin)
	checkAt(orphanMaxInterval)
	assert.Equal(t, []string{executor.MethodClaim, executor.MethodCancel, executor.MethodClaim, executor.MethodCancel}, ot.callsMade())
	assert.InDelta(t, 2*legacyHoldMin, ot.o.legacyHeld(ot.o.items[key]), float64(time.Second))
}

// A report the engine discarded for this dispatch is not given to it again at
// later checks; one checked while no waiter was registered yet still is.
func TestOrphans_rejectedOnce(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "stale")))
	ot.o.markOrphaned(key)

	ot.advance(orphanFirstCheck)
	ot.checkDue(t)
	got := ot.register(t, wi, only("genuine"))
	for range 3 {
		ot.advance(orphanMaxInterval)
		ot.checkDue(t)
	}
	assert.Equal(t, []string{"stale"}, *got, "given once after the waiter registered")
}

// A report the engine discarded is told apart from a later report with the
// same save time, as a row deleted and written again on another daprd can
// hold: that one is given to the waiter.
func TestOrphans_rejectedNotSameTime(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	got := ot.register(t, wi, only("genuine"))
	savedMs := ot.clock.UnixMilli()
	ot.st.Put(orphanTestActivityType, key, "report", report.Row{Reports: []report.Report{{Response: reportOf(wi, "superseded"), SavedMs: savedMs}}})
	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)
	require.Equal(t, []string{"superseded"}, *got)

	ot.st.Put(orphanTestActivityType, key, "report", report.Row{Reports: []report.Report{{Response: reportOf(wi, "genuine"), SavedMs: savedMs}}})
	ot.advance(orphanMaxInterval)
	ot.checkDue(t)
	assert.Equal(t, []string{"superseded", "genuine"}, *got)
}

// A nudge that carries a report saved before the dispatch, as the last report
// of the owner's activation is sent to a stream that attaches later, is not
// given to the waiter: it is another dispatch's, which a tokenless worker's
// report does not show to the engine.
func TestOrphans_nudgeBeforeDispatchSkipped(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	old := report.Report{Response: reportOf(wi, "earlier dispatch"), SavedMs: ot.clock.Add(-time.Hour).UnixMilli()}
	sent := make(chan struct{})
	ot.lock.Lock()
	ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
		if _, err := cb(nudgeOf(old)); err != nil {
			return err
		}
		close(sent)
		<-ctx.Done()
		return ctx.Err()
	}
	ot.lock.Unlock()

	delivered := make(chan string, 1)
	ot.o.track(wi)
	t.Cleanup(ot.pending.RegisterCheckedCallback(executor.PendingKey(executor.TaskTypeActivity, key), func(res pending.Result) bool {
		var resp protos.ActivityResponse
		if proto.Unmarshal(res.Data, &resp) != nil {
			return false
		}
		delivered <- resp.GetResult().GetValue()
		return true
	}))
	ot.startRun(t)
	ot.o.markOrphaned(key)

	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the nudge was not sent")
	}
	select {
	case v := <-delivered:
		assert.Fail(t, "an earlier dispatch's report was given to the waiter", v)
	default:
	}
}

// A nudge that comes while a check runs has the next check run as soon as
// that one ends.
func TestOrphans_nudgeDuringCheck(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	due := ot.o.due()
	require.Len(t, due, 1)

	ot.o.checkSoon(due[0])
	ot.o.reschedule(due[0])
	ot.o.lock.Lock()
	defer ot.o.lock.Unlock()
	assert.Equal(t, ot.clock, due[0].next)
}

func helloOf() *internalsv1pb.InternalInvokeResponse {
	return &internalsv1pb.InternalInvokeResponse{
		Status:  &internalsv1pb.Status{Code: int32(codes.OK)},
		Headers: map[string]*internalsv1pb.ListStringValue{executor.MetadataNudgeOpen: {Values: []string{"true"}}},
	}
}

// While its nudge stream is open to an owner that writes report rows, an
// orphaned waiter reads its row every streamCheckInterval and claims nothing;
// the first stream of a waiter orphaned at registration reads nothing when it
// opens, as the owner pushes what it wrote. A stream opened again reads the
// row once at once. With no owner of this version answering, its reads
// resume a second later, doubling up to orphanMaxInterval, with a claim each,
// as the owner may predate report rows.
func TestOrphans_paceWithStream(t *testing.T) {
	ot := newOrphanTest(t)
	ends := []chan struct{}{make(chan struct{}), make(chan struct{})}
	var opened int
	ot.lock.Lock()
	ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
		ot.lock.Lock()
		opened++
		n := opened
		ot.lock.Unlock()
		if n <= len(ends) {
			if _, err := cb(helloOf()); err != nil {
				return err
			}
			select {
			case <-ends[n-1]:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		// The key's owner now predates report rows: no hello.
		<-ctx.Done()
		return ctx.Err()
	}
	ot.lock.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ot.o.lock.Lock()
	ot.o.runCtx = ctx
	ot.o.lock.Unlock()

	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	ot.register(t, wi, always)
	ot.o.markOrphaned(key)
	item := ot.o.items[key]
	streamOpen := func() bool {
		ot.o.lock.Lock()
		defer ot.o.lock.Unlock()
		return item.streamOpen
	}
	require.Eventually(t, streamOpen, 5*time.Second, time.Millisecond)

	// One read as the first stream opens, which the hello schedules just
	// after it marks the stream open, then one every streamCheckInterval;
	// no claim.
	require.Eventually(t, func() bool { return ot.checkDue(t) == 1 }, 5*time.Second, time.Millisecond, "read as the stream first opens")
	for range 3 {
		ot.advance(streamCheckInterval - time.Second)
		assert.Zero(t, ot.checkDue(t))
		ot.advance(time.Second)
		assert.Equal(t, 1, ot.checkDue(t))
	}
	assert.Empty(t, ot.callsMade(), "no claim toward an owner of this version")

	// The stream ends and opens again at once: one read as it opens.
	close(ends[0])
	require.Eventually(t, func() bool { return ot.streamsOpened() == 2 && streamOpen() }, time.Second, time.Millisecond, "reopened within nudgeReopen")
	assert.Equal(t, 1, ot.checkDue(t), "read as the stream opens again")
	assert.Empty(t, ot.callsMade())

	// It ends again, and the owner now answers as one that predates report
	// rows: a read a second later, with a claim, then doubling.
	close(ends[1])
	require.Eventually(t, func() bool { return ot.streamsOpened() == 3 && !streamOpen() }, time.Second, time.Millisecond)
	ot.advance(orphanFirstCheck)
	assert.Equal(t, 1, ot.checkDue(t))
	assert.Equal(t, []string{executor.MethodClaim}, ot.callsMade())
	ot.advance(2*orphanFirstCheck - time.Millisecond)
	assert.Zero(t, ot.checkDue(t))
	ot.advance(time.Millisecond)
	assert.Equal(t, 1, ot.checkDue(t))
}

// A waiter orphaned by a placement change reads its row as its stream opens:
// its result can have been written before the move reached this daprd.
func TestOrphans_placementChangeReadsOnOpen(t *testing.T) {
	ot := newOrphanTest(t)
	ot.lock.Lock()
	ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
		if _, err := cb(helloOf()); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	ot.lock.Unlock()
	ot.o.lock.Lock()
	ot.o.runCtx = t.Context()
	ot.o.lock.Unlock()

	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	got := make(chan string, 1)
	t.Cleanup(ot.pending.RegisterCheckedCallback(executor.PendingKey(executor.TaskTypeActivity, orphanKey(wi)), func(res pending.Result) bool {
		var resp protos.ActivityResponse
		if proto.Unmarshal(res.Data, &resp) != nil {
			return false
		}
		got <- resp.GetResult().GetValue()
		return true
	}))
	require.NoError(t, ot.reports.Save(t.Context(), orphanKey(wi), reportOf(wi, "written before the move")))
	ot.o.scan(func(*actorsapi.LookupActorRequest) bool { return false })
	require.Eventually(t, func() bool { return ot.checkDue(t) == 1 }, 5*time.Second, time.Millisecond)
	select {
	case v := <-got:
		assert.Equal(t, "written before the move", v)
	default:
		require.Fail(t, "not read as the stream opened")
	}
}

// A waiter never seen orphaned has its key owned here: its sweep reads its
// row and claims nothing.
func TestOrphans_sweepClaimsNothing(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	ot.register(t, wi, always)
	ot.advance(sweepAge)
	assert.Equal(t, 1, ot.checkDue(t))
	assert.Empty(t, ot.callsMade())
}

// Every hello reads the row once at once: the first, as the owner's executor
// actor can have been activated after the report was written, and each one
// the actor router sends when it re-establishes the stream within one stream
// call, as a push can have been lost as the owner's executor actor closed.
func TestOrphans_everyHelloReads(t *testing.T) {
	ot := newOrphanTest(t)
	again := make(chan struct{})
	ot.lock.Lock()
	ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
		if _, err := cb(helloOf()); err != nil {
			return err
		}
		select {
		case <-again:
		case <-ctx.Done():
			return ctx.Err()
		}
		if _, err := cb(helloOf()); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	ot.lock.Unlock()
	ot.o.lock.Lock()
	ot.o.runCtx = t.Context()
	ot.o.lock.Unlock()

	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	ot.register(t, wi, always)
	ot.o.markOrphaned(key)
	item := ot.o.items[key]
	require.Eventually(t, func() bool {
		ot.o.lock.Lock()
		defer ot.o.lock.Unlock()
		return item.streamOpen
	}, 5*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return ot.checkDue(t) == 1 }, 5*time.Second, time.Millisecond, "a read on the first hello")
	assert.Zero(t, ot.checkDue(t))

	close(again)
	require.Eventually(t, func() bool { return ot.checkDue(t) == 1 }, 5*time.Second, time.Millisecond, "a read on the hello after the reconnect")
}

// registerCancel registers a waiter for wi that takes the reports accept says
// so, and records whether its wait failed.
func (ot *orphanTest) registerCancel(t *testing.T, wi *backend.ActivityWorkItem, accept func(*protos.ActivityResponse) bool) func() (taken []string, cancelled int) {
	t.Helper()
	var lock sync.Mutex
	var got []string
	var cancels int
	dereg := ot.pending.RegisterCheckedCallback(executor.PendingKey(executor.TaskTypeActivity, orphanKey(wi)), func(r pending.Result) bool {
		lock.Lock()
		defer lock.Unlock()
		if r.Cancelled {
			cancels++
			ot.o.untrack(wi)
			return true
		}
		var resp protos.ActivityResponse
		require.NoError(t, proto.Unmarshal(r.Data, &resp))
		if !accept(&resp) {
			return false
		}
		got = append(got, resp.GetResult().GetValue())
		ot.o.untrack(wi)
		return true
	})
	t.Cleanup(dereg)
	return func() ([]string, int) {
		lock.Lock()
		defer lock.Unlock()
		return slices.Clone(got), cancels
	}
}

// A refusal fails the wait of the dispatch it belongs to, so that its
// activity runs again whatever the worker did with the report, and goes. It
// belongs to the dispatch whose completion token it carries, when both
// tokens are known; otherwise, as a report does, to a dispatch it was made
// since. A refusal of an earlier dispatch's late report, made after this
// dispatch started, does not fail this one: with a full row, that made the
// activity run again at every janitor pass. One made before the dispatch is
// pruned.
func TestOrphans_refusalFailsOwnDispatch(t *testing.T) {
	for name, tc := range map[string]struct {
		token  string
		at     time.Duration
		ref    string
		failed bool
		left   int
	}{
		"its own token": {token: "t2", at: time.Second, ref: "t2", failed: true},
		"an earlier dispatch's token, made since": {token: "t2", at: time.Second, ref: "t1", left: 1},
		"its token not known yet, made since":     {at: time.Second, ref: "t1", failed: true},
		"no token in the report, made since":      {token: "t2", at: time.Second, failed: true},
		"made before the dispatch":                {token: "t2", at: -time.Hour, ref: "t2"},
	} {
		t.Run(name, func(t *testing.T) {
			ot := newOrphanTest(t)
			wi := orphanWorkItem("wf1", 3)
			key := orphanKey(wi)
			ot.o.track(wi)
			if tc.token != "" {
				ot.o.dispatchedToken(key, tc.token)
			}
			state := ot.registerCancel(t, wi, always)
			ot.st.Put(orphanTestActivityType, key, "report", report.Row{Refusals: []report.Refusal{
				{At: time.UnixMilli(ot.clock.Add(tc.at).UnixMilli()), Token: tc.ref},
			}})

			ot.o.markOrphaned(key)
			ot.advance(orphanFirstCheck)
			ot.checkDue(t)
			_, cancelled := state()
			assert.Equal(t, tc.failed, cancelled == 1)
			row, _, err := ot.reports.Load(t.Context(), key)
			require.NoError(t, err)
			assert.Len(t, row.Refusals, tc.left)
		})
	}
}

// A dispatch that reads its row prunes the reports saved before it, which
// are earlier dispatches', so that a row they filled makes room for its own
// report rather than refuse it until they age out.
func TestOrphans_prunesEarlierReports(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	ot.register(t, wi, only("genuine"))
	var full report.Row
	for i := range 4 {
		full.Reports = append(full.Reports, report.Report{
			Response: reportOf(wi, "earlier "+strconv.Itoa(i)),
			SavedMs:  ot.clock.Add(-time.Hour).UnixMilli() + int64(i),
		})
	}
	ot.st.Put(orphanTestActivityType, key, "report", full)

	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)
	assert.Empty(t, ot.rowOutputs(t, wi), "pruned")
	require.NoError(t, ot.reports.Save(t.Context(), key, reportOf(wi, "genuine")), "the row has room")
}

// A report the waiter takes comes before a refusal in the same row: the
// refused report was another dispatch's.
func TestOrphans_reportTakenBeforeRefusal(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	state := ot.registerCancel(t, wi, always)
	ot.st.Put(orphanTestActivityType, key, "report", report.Row{
		Reports:  []report.Report{{Response: reportOf(wi, "genuine"), SavedMs: ot.clock.UnixMilli()}},
		Refusals: []report.Refusal{{At: time.UnixMilli(ot.clock.Add(time.Second).UnixMilli())}},
	})

	ot.o.markOrphaned(key)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)
	taken, cancelled := state()
	assert.Equal(t, []string{"genuine"}, taken)
	assert.Zero(t, cancelled)
}

// A dispatch that took its report tells the key's owner, which drops the
// copies it kept for a waiter of an older daprd, once the nudge stream said
// that the owner writes report rows: from a push, or from the row read that
// the hello asks for, even as taking the report ends the dispatch and its
// stream. Before the hello, the owner can be an older daprd, which would serve
// the call on an actor that nothing deactivates: it is not told. Nor is any
// owner of a report the waiter did not take, or of a report with no
// completion token, whose copy may be another dispatch's. The waiter takes
// one delivery, as the engine's does.
func TestOrphans_takenTellsOwner(t *testing.T) {
	const own = "own"
	for name, tc := range map[string]struct {
		hello bool
		push  bool
		out   string
		token string
		told  bool
	}{
		"taken from a push":                     {hello: true, push: true, out: own, token: "t1", told: true},
		"taken from the row as the stream ends": {hello: true, out: own, token: "t1", told: true},
		"before the stream said hello":          {push: true, out: own, token: "t1"},
		"a report the waiter did not take":      {hello: true, push: true, out: "another dispatch's", token: "t1"},
		"a report with no token":                {hello: true, push: true, out: own},
	} {
		t.Run(name, func(t *testing.T) {
			ot := newOrphanTest(t)
			wi := orphanWorkItem("wf1", 3)
			key := orphanKey(wi)
			b, err := proto.Marshal(&protos.ActivityResponse{
				InstanceId:      string(wi.InstanceID),
				TaskId:          wi.NewEvent.GetEventId(),
				CompletionToken: tc.token,
				Result:          wrapperspb.String(tc.out),
			})
			require.NoError(t, err)
			r, err := ot.reports.SaveReport(t.Context(), key, b, time.Now())
			require.NoError(t, err)
			ot.lock.Lock()
			ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
				if tc.hello {
					if _, cerr := cb(helloOf()); cerr != nil {
						return cerr
					}
				}
				if tc.push {
					if _, cerr := cb(nudgeOf(r)); cerr != nil {
						return cerr
					}
				}
				<-ctx.Done()
				return ctx.Err()
			}
			ot.lock.Unlock()

			ot.o.track(wi)
			item := ot.o.items[key]
			streamOpen := func() bool {
				ot.o.lock.Lock()
				defer ot.o.lock.Unlock()
				return item.streamOpen
			}
			delivered := make(chan struct{}, 8)
			var took atomic.Bool
			t.Cleanup(ot.pending.RegisterCheckedCallback(executor.PendingKey(executor.TaskTypeActivity, key), func(res pending.Result) bool {
				delivered <- struct{}{}
				var resp protos.ActivityResponse
				if proto.Unmarshal(res.Data, &resp) != nil || resp.GetResult().GetValue() != own || !took.CompareAndSwap(false, true) {
					return false
				}
				ot.o.untrack(wi)
				if !tc.push {
					// The row read's delivery returns once the dispatch's
					// stream has ended with it.
					assert.Eventually(t, func() bool { return !streamOpen() }, 5*time.Second, time.Millisecond)
				}
				return true
			}))
			ot.startRun(t)
			ot.o.markOrphaned(key)
			select {
			case <-delivered:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "the report was not delivered")
			}

			takenCalls := func() []*internalsv1pb.InternalInvokeRequest {
				ot.lock.Lock()
				defer ot.lock.Unlock()
				return slices.Clone(ot.taken)
			}
			if !tc.told {
				time.Sleep(200 * time.Millisecond)
				assert.Empty(t, takenCalls())
				return
			}
			require.Eventually(t, func() bool { return len(takenCalls()) == 1 }, 5*time.Second, 10*time.Millisecond)
			assert.True(t, proto.Equal(executor.TakenRequest(orphanTestExecutorType, key, r.Response), takenCalls()[0]))
		})
	}
}

// A waiter registers for the dispatch of its key this daprd tracks. predates
// tells a result received before that dispatch, by more than the clock skew
// allowed, from one received since; a waiter of no dispatch takes any.
func TestOrphans_predates(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	assert.Nil(t, ot.o.dispatchOf(key), "no dispatch tracked")
	assert.False(t, ot.o.predates(nil, time.Time{}))
	ot.o.track(wi)
	dispatch := ot.o.dispatchOf(key)
	require.NotNil(t, dispatch)
	now := ot.o.now()
	assert.True(t, ot.o.predates(dispatch, now.Add(-rowClockSkew-time.Second)))
	assert.False(t, ot.o.predates(dispatch, now.Add(-rowClockSkew+time.Second)))
}

// A dispatch's report, and the failure of its wait on a refusal, reach only
// the waiter registered for it. A later dispatch of the key is tracked before
// its waiter registers, and meanwhile the earlier dispatch's waiter, still
// registered, gets neither; the later waiter gets the report once it is.
func TestOrphans_deliveryToItsOwnWaiter(t *testing.T) {
	ot := newOrphanTest(t)
	first, rerun := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
	key := orphanKey(first)
	pkey := executor.PendingKey(executor.TaskTypeActivity, key)
	var lock sync.Mutex
	got := map[string][]pending.Result{}
	record := func(who string) func(pending.Result) bool {
		return func(r pending.Result) bool {
			lock.Lock()
			defer lock.Unlock()
			got[who] = append(got[who], r)
			return true
		}
	}
	ot.o.track(first)
	t.Cleanup(ot.pending.RegisterDispatchCallback(pkey, ot.o.dispatchOf(key), record("first")))

	ot.o.track(rerun)
	item := ot.o.items[key]
	taken, settled, _ := ot.o.deliver(item, reportOf(rerun, "the rerun's"))
	assert.False(t, taken)
	assert.False(t, settled, "the rerun still waits")
	ot.o.failWait(t.Context(), item, report.Refusal{At: ot.o.now()})
	lock.Lock()
	assert.Empty(t, got["first"])
	lock.Unlock()

	t.Cleanup(ot.pending.RegisterDispatchCallback(pkey, ot.o.dispatchOf(key), record("rerun")))
	taken, _, _ = ot.o.deliver(item, reportOf(rerun, "the rerun's"))
	assert.True(t, taken)
	lock.Lock()
	defer lock.Unlock()
	require.Len(t, got["rerun"], 1)
	assert.Equal(t, reportOf(rerun, "the rerun's"), got["rerun"][0].Data)
}

// A dispatch whose own refusal is in its row before its waiter registered, as
// when a placement change marked it orphaned first, keeps the refusal until a
// check finds the waiter, whose wait it then fails. Removed before, the waiter
// would wait for a report that the row never holds.
func TestOrphans_refusalKeptUntilWaiterRegisters(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	ot.o.dispatchedToken(key, "t1")
	ot.st.Put(orphanTestActivityType, key, "report", report.Row{Refusals: []report.Refusal{{At: ot.o.now(), Token: "t1"}}})
	item := ot.o.items[key]

	ot.o.check(t.Context(), item)
	row, _, err := ot.reports.Load(t.Context(), key)
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Len(t, row.Refusals, 1, "the refusal stays while no waiter is registered")

	var cancelled atomic.Bool
	t.Cleanup(ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, key), ot.o.dispatchOf(key), func(r pending.Result) bool {
		cancelled.Store(r.Cancelled)
		return true
	}))
	ot.o.check(t.Context(), item)
	assert.True(t, cancelled.Load(), "the waiter's wait failed")
	row, _, err = ot.reports.Load(t.Context(), key)
	require.NoError(t, err)
	assert.Empty(t, row.Refusals)
}
