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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opencensus.io/stats/view"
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
	diag "github.com/dapr/dapr/pkg/diagnostics"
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
	// claimHeaders are the headers the claimed result was parked with.
	claimHeaders map[string]*internalsv1pb.ListStringValue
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
				Headers: ot.claimHeaders,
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
	ot.reports = report.New(af, orphanTestActivityType)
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
// output out, and a completion token of its own, which the waiters that
// register checks as the engine would (see register).
func reportOf(wi *backend.ActivityWorkItem, out string) []byte {
	b, _ := proto.Marshal(&protos.ActivityResponse{
		InstanceId:      string(wi.InstanceID),
		TaskId:          wi.NewEvent.GetEventId(),
		Result:          wrapperspb.String(out),
		CompletionToken: "token of " + out,
	})
	return b
}

// tokenlessReportOf is reportOf with no completion token, as the JS worker
// reports.
func tokenlessReportOf(wi *backend.ActivityWorkItem, out string) []byte {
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
	dereg := ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, orphanKey(wi)), nil, func(r pending.Result) bool {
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

	ot.o.markOrphaned(key, nil)
	assert.Zero(t, ot.checkDue(t), "first check is a second after the orphan mark")

	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "result")))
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
	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "mine")))
	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "another dispatch's")))

	ot.o.markOrphaned(key, nil)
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
	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "other dispatch")))

	ot.o.markOrphaned(key, nil)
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
	dereg := ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, key), nil, func(pending.Result) bool {
		ot.o.untrack(wi)
		return false
	})
	t.Cleanup(dereg)
	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "current dispatch elsewhere")))

	ot.o.markOrphaned(key, nil)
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
	ot.o.markOrphaned(key, nil)
	ot.advance(orphanFirstCheck)
	due := ot.o.due()
	require.Len(t, due, 1)

	ot.o.track(current)
	got := ot.register(t, current, func(*protos.ActivityResponse) bool { return false })
	require.NoError(t, save(t, ot.reports, key, reportOf(current, "current")))
	require.NoError(t, save(t, ot.reports, key, reportOf(current, "late stale")))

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

	ot.o.markOrphaned(key, nil)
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

	ot.o.markOrphaned(orphanKey(wi), nil)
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
	ot.o.markOrphaned(orphanKey(orphan), nil)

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
	ot.o.started(wi)
	ot.o.markOrphaned(orphanKey(wi), nil)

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
	require.NoError(t, save(t, ot.reports, key, []byte("another dispatch's")))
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
	ot.o.started(wi)
	t.Cleanup(ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, key), nil, func(res pending.Result) bool {
		var resp protos.ActivityResponse
		if proto.Unmarshal(res.Data, &resp) != nil {
			return false
		}
		ot.o.untrack(wi)
		got <- resp.GetResult().GetValue()
		return true
	}))
	ot.startRun(t)
	ot.o.markOrphaned(key, nil)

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
	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "genuine")))
	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "stale")))

	ot.o.markOrphaned(key, nil)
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
	withRowRecheck(t, 50*time.Millisecond)
	runPurges(t, purges)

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
	withRowRecheck(t, 50*time.Millisecond)
	runPurges(t, purges)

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
	withRowRecheck(t, 50*time.Millisecond)
	runPurges(t, purges)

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
	withRowRecheck(t, 50*time.Millisecond)
	runPurges(t, purges)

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
	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "result")))

	ot.o.markOrphaned(key, nil)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)

	assert.Empty(t, ot.callsMade())
}

// A result claimed from an owner that predates report rows and not taken here
// is given back to it, for its own waiter; so is a parked cancellation it
// hands over.
func TestOrphans_givesBackWhatIsNotItsOwn(t *testing.T) {
	for name, tc := range map[string]struct {
		aborted bool
		want    []string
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

			ot.o.markOrphaned(orphanKey(wi), nil)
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
		wi := orphanWorkItem("wf1", int32(i))
		ot.o.track(wi)
		ot.o.started(wi)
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
	ot.o.markOrphaned(key, nil)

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
	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "stale")))
	ot.o.markOrphaned(key, nil)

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
	ot.o.markOrphaned(key, nil)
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
	ot.o.started(wi)
	t.Cleanup(ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, key), nil, func(res pending.Result) bool {
		var resp protos.ActivityResponse
		if proto.Unmarshal(res.Data, &resp) != nil {
			return false
		}
		delivered <- resp.GetResult().GetValue()
		return true
	}))
	ot.startRun(t)
	ot.o.markOrphaned(key, nil)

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
	ot.o.markOrphaned(key, nil)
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

// A new dispatch of a key replaces the one before once the engine takes its
// work item, and ends that one's nudge stream then. One whose work item
// never goes leaves the key to the dispatch before, whose waiter still waits,
// unless that one settled meanwhile.
func TestOrphans_replacedDispatch(t *testing.T) {
	setup := func(t *testing.T) (*orphanTest, func() []context.Context) {
		ot := newOrphanTest(t)
		var streams []context.Context
		ot.lock.Lock()
		ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
			ot.lock.Lock()
			streams = append(streams, ctx)
			ot.lock.Unlock()
			if _, err := cb(helloOf()); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
		ot.lock.Unlock()
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		ot.o.lock.Lock()
		ot.o.runCtx = ctx
		ot.o.lock.Unlock()
		return ot, func() []context.Context {
			ot.lock.Lock()
			defer ot.lock.Unlock()
			return slices.Clone(streams)
		}
	}
	current := func(ot *orphanTest, key string) *orphanItem {
		ot.o.lock.Lock()
		defer ot.o.lock.Unlock()
		return ot.o.items[key]
	}

	t.Run("its stream ends once the engine takes the new work item", func(t *testing.T) {
		ot, streams := setup(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		key := orphanKey(first)
		ot.o.track(first)
		ot.o.started(first)
		ot.o.markOrphaned(key, nil)
		require.Eventually(t, func() bool { return len(streams()) == 1 }, 5*time.Second, time.Millisecond)
		ot.o.track(next)
		require.NoError(t, streams()[0].Err(), "open until the engine takes the new work item")
		ot.o.started(next)
		require.Error(t, streams()[0].Err())
		assert.Equal(t, next, current(ot, key).wi)
	})

	t.Run("a work item that never went leaves the key to the one before", func(t *testing.T) {
		ot, streams := setup(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		key := orphanKey(first)
		ot.o.track(first)
		ot.o.started(first)
		ot.o.markOrphaned(key, nil)
		require.Eventually(t, func() bool { return len(streams()) == 1 }, 5*time.Second, time.Millisecond)
		ot.o.track(next)
		ot.o.untrack(next)
		item := current(ot, key)
		require.NotNil(t, item)
		assert.Equal(t, first, item.wi)
		assert.NoError(t, streams()[0].Err(), "its stream stays open")
	})

	t.Run("no stream until the engine takes its work item", func(t *testing.T) {
		ot, streams := setup(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		key := orphanKey(first)
		ot.o.track(first)
		ot.o.started(first)
		ot.o.markOrphaned(key, nil)
		require.Eventually(t, func() bool { return len(streams()) == 1 }, 5*time.Second, time.Millisecond)
		ot.o.track(next)
		ot.o.markAllOrphaned()
		require.Never(t, func() bool { return len(streams()) > 1 }, 100*time.Millisecond, time.Millisecond,
			"a result that came now would name the later dispatch, which has no waiter yet")
		ot.o.started(next)
		require.Eventually(t, func() bool { return len(streams()) == 2 }, 5*time.Second, time.Millisecond)
		require.Error(t, streams()[0].Err())
		require.NoError(t, streams()[1].Err())
	})

	t.Run("the token goes to the one the engine took", func(t *testing.T) {
		ot, _ := setup(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		key := orphanKey(first)
		ot.o.track(first)
		ot.o.track(next)
		ot.o.started(first)
		ot.o.dispatchedToken(key, "token of first")
		ot.o.lock.Lock()
		defer ot.o.lock.Unlock()
		taken, _ := ot.o.findLocked(key, first)
		later, _ := ot.o.findLocked(key, next)
		assert.Equal(t, "token of first", taken.token)
		assert.Empty(t, later.token)
		assert.False(t, later.tokenUnknown)
	})

	t.Run("orphaned meanwhile", func(t *testing.T) {
		ot, _ := setup(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		key := orphanKey(first)
		ot.o.track(first)
		ot.o.started(first)
		ot.o.track(next)
		ot.o.markAllOrphaned()
		ot.o.untrack(next)
		ot.o.lock.Lock()
		defer ot.o.lock.Unlock()
		assert.True(t, ot.o.items[key].orphaned)
	})

	t.Run("one before that settled meanwhile is not restored", func(t *testing.T) {
		ot, _ := setup(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		key := orphanKey(first)
		ot.o.track(first)
		ot.o.started(first)
		ot.o.track(next)
		ot.o.untrack(first)
		ot.o.untrack(next)
		assert.Nil(t, current(ot, key))
	})
}

// An owner of release 1.19 answers a nudge stream as a result watch: with a
// parked result, or a parked cancellation. One the waiter does not take, as
// another dispatch's, is given back to the owner, which keeps it for its own
// waiter, and the key is held off for a while.
func TestOrphans_legacyStreamGivesBack(t *testing.T) {
	for name, tc := range map[string]struct {
		res    func(wi *backend.ActivityWorkItem) *internalsv1pb.InternalInvokeResponse
		method string
	}{
		"a result for another dispatch": {
			res: func(wi *backend.ActivityWorkItem) *internalsv1pb.InternalInvokeResponse {
				return &internalsv1pb.InternalInvokeResponse{
					Status:  &internalsv1pb.Status{Code: int32(codes.OK)},
					Message: &commonv1pb.InvokeResponse{Data: &anypb.Any{Value: reportOf(wi, "another dispatch's")}},
				}
			},
			method: executor.MethodComplete,
		},
		"a cancellation": {
			res: func(*backend.ActivityWorkItem) *internalsv1pb.InternalInvokeResponse {
				return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: int32(codes.Aborted)}}
			},
			method: executor.MethodCancel,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ot := newOrphanTest(t)
			wi := orphanWorkItem("wf1", 3)
			key := orphanKey(wi)
			var served bool
			ot.lock.Lock()
			ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
				ot.lock.Lock()
				first := !served
				served = true
				ot.lock.Unlock()
				if first {
					_, err := cb(tc.res(wi))
					return err
				}
				<-ctx.Done()
				return ctx.Err()
			}
			ot.lock.Unlock()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ot.o.lock.Lock()
			ot.o.runCtx = ctx
			ot.o.lock.Unlock()

			ot.o.track(wi)
			ot.o.started(wi)
			got := ot.register(t, wi, func(*protos.ActivityResponse) bool { return false })
			ot.o.markOrphaned(key, nil)
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.Equal(c, []string{tc.method}, ot.callsMade())
			}, 5*time.Second, time.Millisecond, "given back to the owner")
			if tc.method == executor.MethodComplete {
				assert.Equal(t, []string{"another dispatch's"}, *got)
			}
			assert.Positive(t, ot.o.legacyHeld(ot.o.items[key]), "the key is held off")
		})
	}
}

// While its nudge stream is open to an owner that writes report rows, an
// orphaned waiter reads its row every streamCheckInterval and claims nothing.
// Each stream, the first one too, reads the row once at once as it opens. With no owner of this version answering, its reads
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
	ot.o.started(wi)
	ot.register(t, wi, always)
	ot.o.markOrphaned(key, nil)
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
	ot.o.started(wi)
	got := make(chan string, 1)
	t.Cleanup(ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, orphanKey(wi)), nil, func(res pending.Result) bool {
		var resp protos.ActivityResponse
		if proto.Unmarshal(res.Data, &resp) != nil {
			return false
		}
		got <- resp.GetResult().GetValue()
		return true
	}))
	require.NoError(t, save(t, ot.reports, orphanKey(wi), reportOf(wi, "written before the move")))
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

// A dispatch whose key never left this daprd gets its results from its
// waiter here: a refusal with no token is never its own, whatever its age,
// as one a repeat of an earlier dispatch's result left.
func TestOrphans_sweepTokenlessNotOwn(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	item, got := ot.tokenlessWaiter(t, wi)
	require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, ot.clock))
	ot.advance(sweepAge)
	assert.Equal(t, 1, ot.checkDue(t))
	ot.advance(missGrace)
	ot.checkDue(t)
	_, failed := got()
	assert.Zero(t, failed)
	assert.Len(t, ot.refusalsOf(t, item.key), 1)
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
	ot.o.started(wi)
	ot.register(t, wi, always)
	ot.o.markOrphaned(key, nil)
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
	dereg := ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, orphanKey(wi)), nil, func(r pending.Result) bool {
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

			ot.o.markOrphaned(key, nil)
			ot.advance(orphanFirstCheck)
			ot.checkDue(t)
			if tc.ref == "" {
				// The push of a result with no token may follow its
				// refusal: the dispatch waits for missGrace first.
				_, cancelled := state()
				assert.Zero(t, cancelled)
				ot.advance(missGrace)
				ot.checkDue(t)
			}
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

	ot.o.markOrphaned(key, nil)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)
	assert.Empty(t, ot.rowOutputs(t, wi), "pruned")
	require.NoError(t, save(t, ot.reports, key, reportOf(wi, "genuine")), "the row has room")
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

	ot.o.markOrphaned(key, nil)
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
			r := report.Report{Response: b, SavedMs: time.Now().UnixMilli()}
			push := tokenlessNudgeOf(b, r.SavedMs)
			if tc.token != "" {
				r, err = ot.reports.SaveReport(t.Context(), key, b, time.Now())
				require.NoError(t, err)
				push = nudgeOf(r)
			}
			ot.lock.Lock()
			ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
				if tc.hello {
					if _, cerr := cb(helloOf()); cerr != nil {
						return cerr
					}
				}
				if tc.push {
					if _, cerr := cb(push); cerr != nil {
						return cerr
					}
				}
				<-ctx.Done()
				return ctx.Err()
			}
			ot.lock.Unlock()

			ot.o.track(wi)
			ot.o.started(wi)
			item := ot.o.items[key]
			streamOpen := func() bool {
				ot.o.lock.Lock()
				defer ot.o.lock.Unlock()
				return item.streamOpen
			}
			delivered := make(chan struct{}, 8)
			var took atomic.Bool
			t.Cleanup(ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, key), nil, func(res pending.Result) bool {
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
			ot.o.markOrphaned(key, nil)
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

// save saves response to key's row as received now.
func save(t *testing.T, s *report.Store, key string, response []byte) error {
	t.Helper()
	_, err := s.SaveReport(t.Context(), key, response, time.Now())
	return err
}

// runPurges runs purges until t ends, and waits for it to stop then, before
// withRowRecheck's knob is restored.
func runPurges(t *testing.T, purges *rowPurges) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		purges.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// withRowRecheck reads rows left as recent again after d, for t's purges.
func withRowRecheck(t *testing.T, d time.Duration) {
	t.Helper()
	prev := rowRecheckAfter
	rowRecheckAfter = func() time.Duration { return d }
	t.Cleanup(func() { rowRecheckAfter = prev })
}

// When two dispatches of a key go out after the later one was tracked, on two
// work item streams, their tokens are recorded in either order: the
// dispatch's own token is then not known, and its refusals are told by time,
// as a tokenless worker's are.
func TestOrphans_twoTokensForOneDispatch(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	item := ot.o.items[key]
	ot.o.dispatchedToken(key, "its own")
	ot.o.dispatchedToken(key, "superseded")
	refusals := []report.Refusal{{At: ot.o.now(), Token: "its own"}}
	_, own := ot.o.ownRefusal(item, refusals)
	assert.True(t, own, "its refusal, by time")
	ot.o.dispatchedToken(key, "its own")
	_, own = ot.o.ownRefusal(item, refusals)
	assert.True(t, own, "its token stays unknown")
}

// A refusal records a long completion token as its hash, which still names
// its dispatch.
func TestOrphans_ownRefusalLongToken(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	long := strings.Repeat("t", 1024)
	ot.o.dispatchedToken(key, long)
	_, own := ot.o.ownRefusal(ot.o.items[key], []report.Refusal{{At: ot.o.now(), Token: report.RefusalToken(long)}})
	assert.True(t, own)
	_, own = ot.o.ownRefusal(ot.o.items[key], []report.Refusal{{At: ot.o.now(), Token: report.RefusalToken(long + "x")}})
	assert.False(t, own, "another dispatch's")
}

// A dispatch is stamped again as the engine takes its work item, which can
// wait long after it was tracked for a free activity slot: a report received
// while it waited is an earlier dispatch's.
func TestOrphans_dispatchStampedWhenStarted(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	key := orphanKey(wi)
	ot.o.track(wi)
	tracked := ot.o.now()
	ot.advance(2 * time.Minute)
	ot.o.started(wi)
	item := ot.o.items[key]

	waited := report.Report{Response: reportOf(wi, "an earlier dispatch's"), SavedMs: tracked.Add(time.Minute).UnixMilli()}
	assert.True(t, ot.o.skipReport(item, waited))
	assert.True(t, ot.o.predates(ot.o.dispatchOf(key), waited.SavedAt()))
	since := report.Report{Response: reportOf(wi, "its own"), SavedMs: ot.o.now().UnixMilli()}
	assert.False(t, ot.o.skipReport(item, since))
}

// A dispatch prunes what predates it from a crowded row at once, so that a
// row that earlier dispatches filled makes room for its report. From a row
// with room it prunes only what is AbandonAge old: an earlier dispatch on
// another daprd may not have read its report yet.
func TestOrphans_pruneKeepsRowWithRoom(t *testing.T) {
	for name, tc := range map[string]struct {
		reports int
		kept    bool
	}{
		"a row with room": {reports: 1, kept: true},
		"a crowded row":   {reports: 4},
	} {
		t.Run(name, func(t *testing.T) {
			ot := newOrphanTest(t)
			wi := orphanWorkItem("wf1", 3)
			key := orphanKey(wi)
			ot.o.track(wi)
			earlier := ot.o.now().Add(-2 * time.Minute).UnixMilli()
			reports := make([]report.Report, 0, tc.reports)
			for i := range tc.reports {
				reports = append(reports, report.Report{Response: reportOf(wi, "earlier "+strconv.Itoa(i)), SavedMs: earlier})
			}
			ot.st.Put(orphanTestActivityType, key, "report", report.Row{Reports: reports})

			ot.o.check(t.Context(), ot.o.items[key])
			if tc.kept {
				assert.Len(t, ot.rowOutputs(t, wi), tc.reports)
			} else {
				assert.Empty(t, ot.rowOutputs(t, wi))
			}
		})
	}
}

// A row that a purge deleted is read once more: on Redis, a rewrite that read
// the row before the delete writes it again, as an ETag passes on a key that
// no longer exists. The second read deletes it again.
func TestPurgeReportRows_deletedRowReadAgain(t *testing.T) {
	ot := newOrphanTest(t)
	ot.st.RedisETags = true
	purges := newRowPurges(ot.reports, func(context.Context, string) (bool, error) { return false, nil })
	withRowRecheck(t, time.Second)
	runPurges(t, purges)

	wi := orphanWorkItem("wf1", 0)
	key := orphanKey(wi)
	purgedAt := time.Now()
	ot.st.Put(orphanTestActivityType, key, "report", report.Row{Reports: []report.Report{{Response: reportOf(wi, "x"), SavedMs: purgedAt.Add(-time.Hour).UnixMilli()}}})
	row, etag, err := ot.reports.Load(t.Context(), key)
	require.NoError(t, err)

	purges.add("wf1", []int32{0}, purgedAt)
	require.Eventually(t, func() bool {
		return ot.st.Raw(orphanTestActivityType, key, "report") == nil
	}, 5*time.Second, 10*time.Millisecond, "the purge deletes the row")

	value, err := report.Encode(*row)
	require.NoError(t, err)
	st, err := ot.st.Actors().State(t.Context())
	require.NoError(t, err)
	require.NoError(t, st.TransactionalStateOperation(t.Context(), true, &actorsapi.TransactionalRequest{
		ActorType: orphanTestActivityType,
		ActorID:   key,
		Operations: []actorsapi.TransactionalOperation{{
			Operation: actorsapi.Upsert,
			Request:   actorsapi.TransactionalUpsert{Key: "report", Value: value, ETag: etag, FirstWrite: true},
		}},
	}, false))
	require.NotNil(t, ot.st.Raw(orphanTestActivityType, key, "report"), "the stale rewrite creates the row again")

	assert.Eventually(t, func() bool {
		return ot.st.Raw(orphanTestActivityType, key, "report") == nil
	}, 5*time.Second, 10*time.Millisecond, "the purge reads the row again and deletes it")
}

// An activity waiter counts one wait route: wait_orphan when it registers
// while its key is elsewhere, and nothing more when it is orphaned later, as
// a waiter that counted wait_local at registration is when its key moves.
func TestOrphans_waitOrphanCountedAtRegistration(t *testing.T) {
	routes := routeCounts(t)
	ot := newOrphanTest(t)
	elsewhere, moved := orphanWorkItem("wf1", 1), orphanWorkItem("wf1", 2)
	ot.o.track(elsewhere)
	ot.o.track(moved)
	ot.o.markOrphaned(orphanKey(elsewhere), nil)
	ot.o.markOrphaned(orphanKey(elsewhere), nil)
	ot.o.scan(func(*actorsapi.LookupActorRequest) bool { return false })
	ot.o.markAllOrphaned()
	assert.Equal(t, int64(1), routes(diag.CompletionRouteWaitOrphan))
}

// routeCounts gives the workflow metrics a meter of the test's own, and
// returns the count of a completion route. Tests that use it must not run in
// parallel.
func routeCounts(t *testing.T) func(route string) int64 {
	t.Helper()
	meter := view.NewMeter()
	meter.Start()
	dist := view.Distribution(1, 10)
	require.NoError(t, diag.DefaultWorkflowMonitoring.Init(meter, "test", "default", dist, dist))
	return func(route string) int64 {
		rows, err := meter.RetrieveData("runtime/workflow/completion/route/count")
		require.NoError(t, err)
		var n int64
		for _, row := range rows {
			for _, tag := range row.Tags {
				if tag.Key.Name() == "route" && tag.Value == route {
					n += row.Data.(*view.CountData).Value
				}
			}
		}
		return n
	}
}

// Rows left to read again are read in the order they are due: a purge's first
// pass, due sooner, does not wait behind a recheck queued before it.
func TestPurgeReportRows_readAgainInDueOrder(t *testing.T) {
	ot := newOrphanTest(t)
	var lock sync.Mutex
	var checked []string
	purges := newRowPurges(ot.reports, func(_ context.Context, id string) (bool, error) {
		lock.Lock()
		defer lock.Unlock()
		checked = append(checked, id)
		if id == "y" {
			return false, errors.New("unavailable")
		}
		return false, nil
	})
	checks := func() []string {
		lock.Lock()
		defer lock.Unlock()
		return slices.Clone(checked)
	}
	withRowRecheck(t, time.Second)
	runPurges(t, purges)

	for _, id := range []string{"y", "z"} {
		wi := orphanWorkItem(id, 0)
		ot.st.Put(orphanTestActivityType, orphanKey(wi), "report", report.Row{Reports: []report.Report{{Response: reportOf(wi, "x"), SavedMs: time.Now().UnixMilli()}}})
	}
	// y's first pass is due at once, and its recheck a second later.
	purges.add("y", []int32{0}, time.Now().Add(-time.Second))
	require.Eventually(t, func() bool { return len(checks()) == 1 }, 5*time.Second, 10*time.Millisecond)
	// z's first pass is due half a second later.
	purges.add("z", []int32{0}, time.Now().Add(-500*time.Millisecond))
	require.Eventually(t, func() bool { return len(checks()) >= 3 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"y", "z", "y"}, checks()[:3])
}

// tokenlessWaiter tracks a dispatch of wi and registers its waiter as the
// engine does (see dispatchOf), which records what it is given: the outputs
// it takes, and how many times its wait failed.
func (ot *orphanTest) tokenlessWaiter(t *testing.T, wi *backend.ActivityWorkItem) (*orphanItem, func() ([]string, int)) {
	t.Helper()
	ot.o.track(wi)
	ot.o.started(wi)
	return ot.tokenlessWaiterOf(t, wi)
}

// tokenlessWaiterOf registers the waiter of tokenlessWaiter for wi, which
// is tracked.
func (ot *orphanTest) tokenlessWaiterOf(t *testing.T, wi *backend.ActivityWorkItem) (*orphanItem, func() ([]string, int)) {
	t.Helper()
	key := orphanKey(wi)
	var lock sync.Mutex
	var got []string
	var failed int
	t.Cleanup(ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, key), ot.o.dispatchOf(key), func(r pending.Result) bool {
		lock.Lock()
		defer lock.Unlock()
		if r.Cancelled {
			failed++
			return true
		}
		var resp protos.ActivityResponse
		require.NoError(t, proto.Unmarshal(r.Data, &resp))
		got = append(got, resp.GetResult().GetValue())
		return true
	}))
	ot.o.lock.Lock()
	item := ot.o.items[key]
	ot.o.lock.Unlock()
	return item, func() ([]string, int) {
		lock.Lock()
		defer lock.Unlock()
		return slices.Clone(got), failed
	}
}

// tokenlessNudgeOf is the push of a result with no completion token, data,
// that the key's owner received at ms (see executor.completeTokenless).
func tokenlessNudgeOf(data []byte, ms int64) *internalsv1pb.InternalInvokeResponse {
	n := nudgeOf(report.Report{Response: data, SavedMs: ms})
	n.Headers[executor.MetadataTokenless] = &internalsv1pb.ListStringValue{Values: []string{"true"}}
	return n
}

// refusalsOf returns the refusals of key's row.
func (ot *orphanTest) refusalsOf(t *testing.T, key string) []report.Refusal {
	t.Helper()
	row, _, err := ot.reports.Load(t.Context(), key)
	require.NoError(t, err)
	if row == nil {
		return nil
	}
	return row.Refusals
}

// A result with no completion token that the key's owner pushes goes to the
// dispatch whose stream it was pushed on, which removes the refusal recorded
// for it from the row once it takes it, and never fails on that refusal.
func TestOrphans_tokenlessPushed(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	item, got := ot.tokenlessWaiter(t, wi)
	ot.o.lock.Lock()
	ot.o.runCtx = t.Context()
	ot.o.lock.Unlock()
	at := time.UnixMilli(ot.clock.UnixMilli())
	require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, at))
	require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, at.Add(time.Second)))

	ot.o.nudged(item, tokenlessNudgeOf(tokenlessReportOf(wi, "result"), at.UnixMilli()))
	outs, failed := got()
	assert.Equal(t, []string{"result"}, outs)
	assert.Zero(t, failed)
	refusals := ot.refusalsOf(t, item.key)
	require.Len(t, refusals, 1, "the refusal of the result taken went")
	assert.True(t, at.Add(time.Second).Equal(refusals[0].At))
}

// A result with no completion token is never read from a row: no owner of
// this version writes one there, and the engine would take it for whichever
// dispatch of the key waits.
func TestOrphans_tokenlessRowSkipped(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	item, got := ot.tokenlessWaiter(t, wi)
	ot.st.Put(orphanTestActivityType, item.key, "report", report.Row{Reports: []report.Report{{Response: tokenlessReportOf(wi, "result"), SavedMs: ot.clock.UnixMilli()}}})
	ot.o.markOrphaned(item.key, nil)
	ot.advance(orphanFirstCheck)
	ot.checkDue(t)
	outs, failed := got()
	assert.Empty(t, outs)
	assert.Zero(t, failed)
}

// A refusal with no token, which the key's owner records for a result with
// no completion token, fails the wait of a dispatch that does not know it is
// not its own, once: the result may have reached the owner while the
// dispatch's stream was not attached, so the activity runs again. The
// refusal goes, so that the dispatch that runs it again does not fail on it
// too. Before the waiter registers, it stays for a later check.
func TestOrphans_tokenlessMissed(t *testing.T) {
	t.Run("fails the wait once", func(t *testing.T) {
		routes := routeCounts(t)
		ot := newOrphanTest(t)
		wi := orphanWorkItem("wf1", 3)
		item, got := ot.tokenlessWaiter(t, wi)
		require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, ot.clock))
		ot.o.markOrphaned(item.key, nil)
		ot.advance(orphanFirstCheck)
		ot.checkDue(t)
		_, failed := got()
		assert.Zero(t, failed, "its push may follow the refusal")
		ot.advance(missGrace - time.Millisecond)
		ot.checkDue(t)
		_, failed = got()
		assert.Zero(t, failed)
		ot.advance(time.Millisecond)
		require.Equal(t, 1, ot.checkDue(t), "checked again once missGrace has passed")
		outs, failed := got()
		assert.Empty(t, outs)
		assert.Equal(t, 1, failed)
		assert.Empty(t, ot.refusalsOf(t, item.key))
		assert.Equal(t, int64(1), routes(diag.CompletionRouteOrphanMissed))
	})

	t.Run("before registration", func(t *testing.T) {
		ot := newOrphanTest(t)
		wi := orphanWorkItem("wf1", 3)
		ot.o.track(wi)
		key := orphanKey(wi)
		require.NoError(t, ot.reports.SaveMiss(t.Context(), key, ot.clock))
		ot.o.markOrphaned(key, nil)
		ot.advance(orphanFirstCheck)
		ot.checkDue(t)
		assert.Len(t, ot.refusalsOf(t, key), 1)
	})

	t.Run("one made before the dispatch", func(t *testing.T) {
		ot := newOrphanTest(t)
		wi := orphanWorkItem("wf1", 3)
		item, got := ot.tokenlessWaiter(t, wi)
		require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, ot.clock.Add(-time.Hour)))
		ot.o.markOrphaned(item.key, nil)
		ot.advance(orphanFirstCheck)
		ot.checkDue(t)
		ot.advance(missGrace)
		ot.checkDue(t)
		_, failed := got()
		assert.Zero(t, failed)
	})

	// The owner records the refusal before it pushes the result: a check
	// that reads the row between the two waits for the push, which the
	// dispatch takes, and does not fail on the refusal.
	t.Run("its push follows the refusal", func(t *testing.T) {
		ot := newOrphanTest(t)
		wi := orphanWorkItem("wf1", 3)
		item, got := ot.tokenlessWaiter(t, wi)
		ot.o.lock.Lock()
		ot.o.runCtx = t.Context()
		ot.o.lock.Unlock()
		at := time.UnixMilli(ot.clock.Add(time.Second).UnixMilli())
		require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, at))
		ot.o.markOrphaned(item.key, nil)
		ot.advance(orphanFirstCheck)
		ot.checkDue(t)
		ot.o.nudged(item, tokenlessNudgeOf(tokenlessReportOf(wi, "its own"), at.UnixMilli()))
		ot.advance(missGrace)
		ot.checkDue(t)
		outs, failed := got()
		assert.Equal(t, []string{"its own"}, outs)
		assert.Zero(t, failed)
		assert.Empty(t, ot.refusalsOf(t, item.key), "the dispatch that took it removed its refusal")
	})
}

// openStream has the nudge streams of ot say hello, and stay open.
func (ot *orphanTest) openStream() {
	ot.lock.Lock()
	defer ot.lock.Unlock()
	ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
		if _, err := cb(helloOf()); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
}

// A dispatch whose key's owner is elsewhere as its waiter registers holds its
// work item until its nudge stream is open and it has read the row since.
// The refusals with no token that the row held then are not its own, whose
// worker had not run: it does not fail on them, as the rerun of a dispatch
// whose wait failed does not on the result of that dispatch's worker, which
// still ran. One recorded after the hold fails its wait.
func TestOrphans_holdUntilStreamOpen(t *testing.T) {
	ot := newOrphanTest(t)
	ot.openStream()
	ot.startRun(t)
	wi := orphanWorkItem("wf1", 3)
	item, got := ot.tokenlessWaiter(t, wi)
	require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, ot.clock))

	ot.o.markOrphaned(item.key, item)
	start := time.Now()
	ot.o.hold(t.Context(), item)
	assert.Less(t, time.Since(start), streamHold, "released as the stream opened")
	ot.o.lock.Lock()
	assert.True(t, item.streamOpen)
	assert.False(t, item.holding)
	ot.o.lock.Unlock()

	ot.o.check(t.Context(), item)
	_, failed := got()
	assert.Zero(t, failed, "the refusal the row held as it held its work item is not its own")
	assert.Len(t, ot.refusalsOf(t, item.key), 1)

	require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, ot.clock.Add(time.Second)))
	ot.o.check(t.Context(), item)
	_, failed = got()
	assert.Zero(t, failed, "its push may follow the refusal")
	ot.advance(missGrace)
	ot.o.check(t.Context(), item)
	_, failed = got()
	assert.Equal(t, 1, failed, "a refusal recorded since is")
}

// A dispatch whose stream does not open, as to an owner that predates nudge
// streams, holds its work item for streamHold, and reads the row itself.
func TestOrphans_holdBounded(t *testing.T) {
	ot := newOrphanTest(t)
	ot.startRun(t)
	wi := orphanWorkItem("wf1", 3)
	item, got := ot.tokenlessWaiter(t, wi)
	require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, ot.clock))

	ot.o.markOrphaned(item.key, item)
	start := time.Now()
	ot.o.hold(t.Context(), item)
	assert.GreaterOrEqual(t, time.Since(start), streamHold)

	ot.o.check(t.Context(), item)
	_, failed := got()
	assert.Zero(t, failed, "the refusal the row held as it held its work item is not its own")
}

// A dispatch whose key is here as its waiter registers, or that has no
// stream, holds nothing.
func TestOrphans_holdOnlyOrphaned(t *testing.T) {
	ot := newOrphanTest(t)
	ot.startRun(t)
	wi := orphanWorkItem("wf1", 3)
	item, _ := ot.tokenlessWaiter(t, wi)
	start := time.Now()
	ot.o.hold(t.Context(), item)
	ot.o.hold(t.Context(), nil)
	assert.Less(t, time.Since(start), streamHold)
}

// The results with no completion token pushed to a dispatch are not missed:
// it does not fail on their refusals, whether it took them or not, as one
// pushed while it held its work item.
func TestOrphans_tokenlessPushedKnown(t *testing.T) {
	ot := newOrphanTest(t)
	wi := orphanWorkItem("wf1", 3)
	ot.o.track(wi)
	ot.o.started(wi)
	key := orphanKey(wi)
	ot.o.lock.Lock()
	item := ot.o.items[key]
	ot.o.runCtx = t.Context()
	ot.o.lock.Unlock()
	at := time.UnixMilli(ot.clock.UnixMilli())
	require.NoError(t, ot.reports.SaveMiss(t.Context(), key, at))
	ot.o.nudged(item, tokenlessNudgeOf(tokenlessReportOf(wi, "an earlier worker's"), at.UnixMilli()))

	_, got := ot.tokenlessWaiterOf(t, wi)
	ot.o.check(t.Context(), item)
	_, failed := got()
	assert.Zero(t, failed)
}

// A result with no completion token pushed while the dispatch holds its work
// item is another dispatch's, as no worker has run this one's: it is not
// delivered, its refusal stays in the row for the dispatch that may have
// missed it, and this dispatch does not fail on it.
func TestOrphans_tokenlessPushedHolding(t *testing.T) {
	ot := newOrphanTest(t)
	ot.startRun(t)
	wi := orphanWorkItem("wf1", 3)
	item, got := ot.tokenlessWaiter(t, wi)
	at := time.UnixMilli(ot.clock.UnixMilli())
	require.NoError(t, ot.reports.SaveMiss(t.Context(), item.key, at))

	ot.o.lock.Lock()
	item.holding = true
	ot.o.lock.Unlock()
	ot.o.nudged(item, tokenlessNudgeOf(tokenlessReportOf(wi, "an earlier worker's"), at.UnixMilli()))
	results, failed := got()
	assert.Empty(t, results, "a result pushed as it held its work item is not its own")
	assert.Zero(t, failed)
	assert.Len(t, ot.refusalsOf(t, item.key), 1)

	ot.o.lock.Lock()
	item.holding = false
	ot.o.lock.Unlock()
	ot.o.check(t.Context(), item)
	results, failed = got()
	assert.Empty(t, results)
	assert.Zero(t, failed, "the refusal of a result pushed to it is not missed")
}

// An owner of release 1.19 parks a result it was handed without the marks
// that a daprd of this version gave its copy (executor.MetadataRowed,
// executor.MetadataReceivedMs): a result with no completion token that was
// handed off to it may be a copy of a result that a dispatch took from its
// row already. It also parks a copy, marked forwarded, of a result it
// delivers to a waiter of its own. Claimed, or sent on the nudge stream that
// such an owner answers as a result watch, either is refused, and not given
// back. A result with a token, or one that is not a copy, is delivered.
func TestOrphans_legacyHandedOffTokenless(t *testing.T) {
	handedOff := map[string]*internalsv1pb.ListStringValue{
		executor.MetadataTaskType:  {Values: []string{executor.TaskTypeActivity}},
		executor.MetadataForwarded: {Values: []string{"true"}},
		executor.MetadataHandoffs:  {Values: []string{"1"}},
	}
	notHandedOff := map[string]*internalsv1pb.ListStringValue{
		executor.MetadataTaskType: {Values: []string{executor.TaskTypeActivity}},
	}
	deliveredCopy := map[string]*internalsv1pb.ListStringValue{
		executor.MetadataTaskType:  {Values: []string{executor.TaskTypeActivity}},
		executor.MetadataForwarded: {Values: []string{"true"}},
	}
	for name, tc := range map[string]struct {
		report    func(wi *backend.ActivityWorkItem) []byte
		headers   map[string]*internalsv1pb.ListStringValue
		delivered bool
	}{
		"handed off with no token": {report: func(wi *backend.ActivityWorkItem) []byte { return tokenlessReportOf(wi, "result") }, headers: handedOff},
		"handed off with a token":  {report: func(wi *backend.ActivityWorkItem) []byte { return reportOf(wi, "result") }, headers: handedOff, delivered: true},
		"not handed off":           {report: func(wi *backend.ActivityWorkItem) []byte { return tokenlessReportOf(wi, "result") }, headers: notHandedOff, delivered: true},
		"delivered copy, no token": {report: func(wi *backend.ActivityWorkItem) []byte { return tokenlessReportOf(wi, "result") }, headers: deliveredCopy},
		"delivered copy, a token":  {report: func(wi *backend.ActivityWorkItem) []byte { return reportOf(wi, "result") }, headers: deliveredCopy, delivered: true},
	} {
		t.Run(name, func(t *testing.T) {
			check := func(t *testing.T, ot *orphanTest, got func() ([]string, int)) {
				t.Helper()
				outs, failed := got()
				if tc.delivered {
					assert.Equal(t, []string{"result"}, outs)
					assert.Zero(t, failed)
				} else {
					assert.Empty(t, outs)
					assert.Equal(t, 1, failed, "its wait failed")
				}
				assert.NotContains(t, ot.callsMade(), executor.MethodComplete, "not given back")
			}

			t.Run("claimed", func(t *testing.T) {
				ot := newOrphanTest(t)
				wi := orphanWorkItem("wf1", 3)
				item, got := ot.tokenlessWaiter(t, wi)
				ot.lock.Lock()
				ot.claimed = tc.report(wi)
				ot.claimHeaders = tc.headers
				ot.lock.Unlock()
				ot.o.markOrphaned(item.key, nil)
				ot.advance(orphanFirstCheck)
				ot.checkDue(t)
				check(t, ot, got)
			})

			t.Run("on the stream", func(t *testing.T) {
				ot := newOrphanTest(t)
				wi := orphanWorkItem("wf1", 3)
				var served bool
				ot.lock.Lock()
				ot.stream = func(ctx context.Context, cb func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
					ot.lock.Lock()
					first := !served
					served = true
					ot.lock.Unlock()
					if first {
						_, err := cb(&internalsv1pb.InternalInvokeResponse{
							Status:  &internalsv1pb.Status{Code: int32(codes.OK)},
							Headers: tc.headers,
							Message: &commonv1pb.InvokeResponse{Data: &anypb.Any{Value: tc.report(wi)}},
						})
						return err
					}
					<-ctx.Done()
					return ctx.Err()
				}
				ot.lock.Unlock()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				ot.o.lock.Lock()
				ot.o.runCtx = ctx
				ot.o.lock.Unlock()
				item, got := ot.tokenlessWaiter(t, wi)
				ot.o.markOrphaned(item.key, nil)
				require.EventuallyWithT(t, func(c *assert.CollectT) {
					outs, failed := got()
					assert.Equal(c, 1, len(outs)+failed)
				}, 5*time.Second, time.Millisecond)
				check(t, ot, got)
			})
		})
	}
}

// A dispatch that a later one replaced is still delivered to until the
// engine takes the later one's work item, its push too: its waiter waits
// until then. The engine's waiter for a work item it took while a later one
// waited for it is the taken one's (see dispatchOf). A later dispatch whose
// work item never goes to the engine leaves the key to the one before, whose
// row is read at once.
func TestOrphans_replacedStillDelivered(t *testing.T) {
	t.Run("a push", func(t *testing.T) {
		ot := newOrphanTest(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		item, got := ot.tokenlessWaiter(t, first)
		ot.o.track(next)
		ot.o.lock.Lock()
		ot.o.runCtx = t.Context()
		ot.o.lock.Unlock()
		ot.o.nudged(item, tokenlessNudgeOf(tokenlessReportOf(first, "result"), ot.clock.UnixMilli()))
		outs, failed := got()
		assert.Equal(t, []string{"result"}, outs)
		assert.Zero(t, failed)
	})

	t.Run("the waiter is the taken one's", func(t *testing.T) {
		ot := newOrphanTest(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		key := orphanKey(first)
		ot.o.track(first)
		ot.o.track(next)
		ot.o.started(first)
		ot.o.lock.Lock()
		want := ot.o.items[key].replaced
		ot.o.lock.Unlock()
		assert.Same(t, want, ot.o.dispatchOf(key))
		ot.o.started(next)
		ot.o.lock.Lock()
		want = ot.o.items[key]
		ot.o.lock.Unlock()
		assert.Same(t, want, ot.o.dispatchOf(key))
	})

	t.Run("orphaned and read in its own right", func(t *testing.T) {
		ot := newOrphanTest(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		key := orphanKey(first)
		ot.o.track(first)
		ot.o.started(first)
		ot.o.track(next)
		dispatch := ot.o.dispatchOf(key)
		var got []string
		t.Cleanup(ot.pending.RegisterDispatchCallback(executor.PendingKey(executor.TaskTypeActivity, key), dispatch, func(r pending.Result) bool {
			var resp protos.ActivityResponse
			require.NoError(t, proto.Unmarshal(r.Data, &resp))
			got = append(got, resp.GetResult().GetValue())
			return true
		}))
		ot.o.markOrphaned(key, dispatch)
		ot.o.lock.Lock()
		head := ot.o.items[key]
		require.Same(t, dispatch, head.replaced, "the waiter is the taken dispatch's")
		assert.True(t, head.replaced.orphaned)
		assert.False(t, head.orphaned, "the later dispatch has no waiter yet")
		ot.o.lock.Unlock()

		require.NoError(t, save(t, ot.reports, key, reportOf(first, "result")))
		ot.advance(orphanFirstCheck)
		ot.checkDue(t)
		assert.Equal(t, []string{"result"}, got)
	})

	t.Run("left to the one before, read at once", func(t *testing.T) {
		ot := newOrphanTest(t)
		first, next := orphanWorkItem("wf1", 3), orphanWorkItem("wf1", 3)
		item, _ := ot.tokenlessWaiter(t, first)
		ot.o.markOrphaned(item.key, nil)
		ot.advance(time.Minute)
		ot.checkDue(t)
		ot.o.lock.Lock()
		require.True(t, item.next.After(ot.clock), "not due")
		ot.o.lock.Unlock()
		ot.o.track(next)
		ot.o.untrack(next)
		ot.o.lock.Lock()
		defer ot.o.lock.Unlock()
		assert.Same(t, item, ot.o.items[item.key])
		assert.Equal(t, ot.clock, item.next, "read at once")
	})
}
