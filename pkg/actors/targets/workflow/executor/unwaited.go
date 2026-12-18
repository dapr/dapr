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
	"time"

	"google.golang.org/protobuf/types/known/anypb"

	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

// completeUnwaited handles an activity result for which no waiter is registered
// on this daprd: the daprd that dispatched the activity is another one, as when
// placement moved the key after the dispatch. Kept only in this daprd's memory,
// the result could wait for ever: nothing tells the dispatcher where it is. So
// it is written as a report row, which the dispatcher reads from its own app's
// state, and the answer says so. A nudge stream attached for the key is told at
// once. Without one, a copy is also parked, as before, for the waiter of a
// daprd that predates the report row, which takes it on a watch stream, or from
// the handoff when the key moves back to it; when the slot holds an earlier
// result, the copy waits for it to free, as before, but for at most
// unwaitedParkWait. A parked copy is kept, as before, until something takes it
// or a retirement hands it off, or until a nudge stream attaches, whose
// dispatcher reads the row. There is no forward to the sibling-format key: its
// "<instanceID>/<taskID>" form is older than release 1.19, whose waiters
// register under the same key as this version's.
//
// Must be called with mu held; it releases it.
func (e *executor) completeUnwaited(ctx context.Context, d *internalsv1pb.InternalInvokeResponse, data []byte) (func() bool, *internalsv1pb.InternalInvokeResponse, error) {
	e.pendingWrites++
	e.mu.Unlock()

	// The row first: a result that is not written fails the call, which the
	// sender retries, and leaves no copy behind. This runs inside the
	// actor's invocation, which a halt waits for, so the write ends when the
	// actor closes. The call then fails as closed, as any call to a closed
	// actor does, so that the sender forwards the result to the key's new
	// owner rather than give it up.
	if err := e.writeRow(ctx, data, true); err != nil {
		e.mu.Lock()
		closed := e.closedLocked()
		idle := !closed && e.idleLocked() && len(e.completeCh) == 0
		e.mu.Unlock()
		if idle {
			e.tryDeactivate()
		}
		if closed {
			return nil, nil, targeterrors.NewClosed("executor")
		}
		return nil, nil, err
	}

	e.mu.Lock()
	if e.closedLocked() {
		// A halt closed the actor while the row was written, and handed off
		// what was parked without this copy. As for any completion that
		// reaches a closed actor, the sender delivers it again, to the key's
		// current actor.
		e.mu.Unlock()
		return nil, nil, targeterrors.NewClosed("executor")
	}
	switch {
	case !e.copyWantedLocked():
	case e.parkLocked(d):
	default:
		// The slot holds an earlier result. The row is written, so the
		// answer does not wait for the slot.
		e.waiting = append(e.waiting, d)
		freed := e.slotFreed
		go e.parkWhenFree(d, freed)
	}
	idle := !e.closedLocked() && e.idleLocked() && len(e.completeCh) == 0
	e.mu.Unlock()
	if idle {
		e.tryDeactivate()
	}

	return nil, headerResponse(map[string]string{MetadataDelivered: "false", MetadataReportRow: headerTrue}), nil
}

// unwaitedParkWait bounds how long a copy for a watch stream of an older
// daprd waits for the slot while it holds an earlier result. Such a stream
// takes the earlier one within moments.
const unwaitedParkWait = 10 * time.Second

// legacyWatchWindow is how long after a watch stream of an older daprd last
// attached or ended copies are still parked for it while nudge streams wait.
// Such a stream attaches again within moments while its waiter waits.
const legacyWatchWindow = 30 * time.Second

func (f *factory) watchWindow() time.Duration {
	if f.legacyWatchWindow > 0 {
		return f.legacyWatchWindow
	}
	return legacyWatchWindow
}

// parkWhenFree parks d, which waits in e.waiting, once the completeCh slot
// frees, for at most unwaitedParkWait. A retirement takes d from e.waiting
// when it closes the actor, and hands it off.
func (e *executor) parkWhenFree(d *internalsv1pb.InternalInvokeResponse, freed chan struct{}) {
	timer := time.NewTimer(unwaitedParkWait)
	defer timer.Stop()
	for {
		select {
		case <-freed:
		case <-e.closeCh:
			return
		case <-timer.C:
			e.stopWaiting(d)
			return
		}
		e.mu.Lock()
		if e.closedLocked() {
			e.mu.Unlock()
			return
		}
		if !e.copyWantedLocked() {
			e.mu.Unlock()
			e.stopWaiting(d)
			return
		}
		if e.parkLocked(d) {
			e.waiting = slices.DeleteFunc(e.waiting, func(w *internalsv1pb.InternalInvokeResponse) bool { return w == d })
			e.mu.Unlock()
			return
		}
		freed = e.slotFreed
		e.mu.Unlock()
	}
}

// stopWaiting drops d from e.waiting unparked, unless a retirement took it,
// and lets the actor deactivate if nothing else keeps it.
func (e *executor) stopWaiting(d *internalsv1pb.InternalInvokeResponse) {
	e.mu.Lock()
	if e.closedLocked() {
		e.mu.Unlock()
		return
	}
	e.waiting = slices.DeleteFunc(e.waiting, func(w *internalsv1pb.InternalInvokeResponse) bool { return w == d })
	idle := e.idleLocked() && len(e.completeCh) == 0 && len(e.watchLock) == 0
	e.mu.Unlock()
	if idle {
		e.tryDeactivate()
	}
}

// copyWantedLocked reports whether a result written as a row is also parked
// as a copy, for the waiter of a daprd that predates report rows: unless
// nudge streams wait, which have the report already, and no watch stream of
// such a daprd attached within legacyWatchWindow. Must be called with mu held.
func (e *executor) copyWantedLocked() bool {
	return e.nudgeWatchers == 0 || len(e.watchLock) > 0 || time.Since(e.watchedAt) < e.watchWindow()
}

// dropCopyLocked drops an activity result parked as a copy once a copy is no
// longer wanted: a nudge stream attached, whose dispatcher reads the row,
// and no older daprd's waiter has watched. A parked completion of the other
// task type stays. Must be called with mu held.
func (e *executor) dropCopyLocked() {
	if e.reports == nil || e.copyWantedLocked() {
		return
	}
	select {
	case d := <-e.completeCh:
		if parkedTaskType(d) == TaskTypeActivity {
			e.slotFreedLocked()
		} else {
			e.parkLocked(d)
		}
	default:
	}
}

// idleLocked reports whether nothing keeps the actor alive: no completion
// displaced for the colliding other task type, no nudge stream, no report
// row write in flight, and no copy waiting for the slot. Must be called with
// mu held.
func (e *executor) idleLocked() bool {
	return e.displaced == nil && e.nudgeWatchers == 0 && e.pendingWrites == 0 && len(e.waiting) == 0
}

// watchNudge serves a nudge stream (MetadataNudge): each report row written
// for the key is told as a response with MetadataReportRow "true" and no
// result. It holds no result and takes nothing parked, so it does not take
// watchLock, which a result watcher of an older daprd needs.
func (e *executor) watchNudge(ctx context.Context, stream func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
	e.mu.Lock()
	e.nudgeWatchers++
	e.dropCopyLocked()
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		e.nudgeWatchers--
		idle := e.idleLocked() && len(e.completeCh) == 0 && len(e.watchLock) == 0
		e.mu.Unlock()
		if idle {
			e.tryDeactivate()
		}
	}()

	// Every attach says first that the stream is open, which tells the
	// dispatcher, after a reconnect too, to read the row once: a push can be
	// lost as an earlier activation closed. A row written in this activation
	// before the stream attached is then sent at once: the report can reach
	// the owner just before its dispatcher's stream does.
	if done, err := stream(headerResponse(map[string]string{MetadataNudgeOpen: headerTrue})); err != nil || done {
		return err
	}
	var seen uint64
	for {
		e.mu.Lock()
		gen, last, nudged := e.nudgeGen, e.lastReport, e.nudged
		e.mu.Unlock()
		if gen != seen {
			// Every row written since the last nudge, including one
			// written while the previous nudge was being sent, gets one;
			// it carries the newest report, and the dispatcher reads the
			// row for any other.
			seen = gen
			done, err := stream(nudgeResponse(last))
			if err != nil || done {
				return err
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.closeCh:
			return targeterrors.NewClosed("executor")
		case <-nudged:
		}
	}
}

// nudgeResponse is the nudge for a report row write of r: r itself, so that
// the dispatcher has it without reading the row.
func nudgeResponse(r report.Report) *internalsv1pb.InternalInvokeResponse {
	res := headerResponse(map[string]string{
		MetadataNudgeOpen: headerTrue,
		MetadataReportRow: headerTrue,
		MetadataSavedMs:   strconv.FormatInt(r.SavedMs, 10),
	})
	res.Message = &commonv1pb.InvokeResponse{Data: &anypb.Any{Value: r.Response}}
	return res
}

// onClose calls fn once the actor closes, until the returned stop is called.
func (e *executor) onClose(fn func()) (stop func()) {
	done := make(chan struct{})
	go func() {
		select {
		case <-e.closeCh:
			fn()
		case <-done:
		}
	}()
	return func() { close(done) }
}

// failReportRowForTest is a test-only fault injection: the first N report row
// writes fail, as a failed state store write does. Not a supported production
// knob.
var failReportRowForTest = common.TestBudget("DAPR_WORKFLOW_TEST_FAIL_REPORT_ROWS")

// rejected answers an activity result that the waiter on this daprd
// discarded, as another dispatch's result: the waiter is for another dispatch
// of the key, and the dispatch the result is for waits on another daprd. As
// for a result with no waiter here, it is written as a report row, for that
// dispatch to read, rather than answered as delivered.
func (e *executor) rejected(ctx context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
	if taskTypeOf(req, e.actorID) != TaskTypeActivity || e.reports == nil {
		return headerResponse(map[string]string{MetadataDelivered: "false"}), nil
	}
	// This runs after the actor's invocation ended, which no halt waits
	// for, so the write is not cut short when the actor closes.
	e.mu.Lock()
	e.pendingWrites++
	e.mu.Unlock()
	if err := e.writeRow(ctx, req.GetMessage().GetData().GetValue(), false); err != nil {
		return nil, err
	}
	return headerResponse(map[string]string{MetadataDelivered: "false", MetadataReportRow: headerTrue}), nil
}

// writeRow writes data as a report row and nudges the key's nudge streams.
// The caller counted it in pendingWrites, which writeRow releases: while it
// runs, the actor neither asks to deactivate nor closes on such a request.
// With endOnClose, the write ends when the actor closes all the same, as a
// halt does, rather than hold up the halt: the call then fails, and the
// sender forwards the result to the key's new owner. A nudge is skipped once
// the actor closed: its streams ended with it, and their dispatchers read
// the row on their next check.
func (e *executor) writeRow(ctx context.Context, data []byte, endOnClose bool) error {
	defer func() {
		e.mu.Lock()
		e.pendingWrites--
		e.mu.Unlock()
	}()
	if failReportRowForTest() {
		log.Warnf("TEST INJECTION: failing the report row write of activity '%s'", e.actorID)
		return errors.New("test injection: report row write failed")
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if endOnClose {
		stop := e.onClose(cancel)
		defer stop()
	}
	r, err := e.reports.SaveReport(sctx, e.actorID, data)
	if errors.Is(err, report.ErrRefused) {
		// Saved as a refusal, which fails the wait of the key's dispatch so
		// that its activity runs again, whatever the worker does: an older
		// worker drops a report whose call failed. Nudge streams are told,
		// with no report, to read the row.
		log.Warnf("A result of activity '%s', which has no waiter for it on this daprd, did not fit its report row: the dispatch waiting for it runs the activity again", e.actorID)
		r, err = report.Report{}, nil
	}
	if err != nil {
		log.Warnf("Failed to write the report row of activity '%s', which has no waiter for it on this daprd: %v", e.actorID, err)
		return err
	}

	e.mu.Lock()
	if !e.closedLocked() {
		e.lastReport = r
		e.nudgeGen++
		close(e.nudged)
		e.nudged = make(chan struct{})
	}
	e.mu.Unlock()
	return nil
}
