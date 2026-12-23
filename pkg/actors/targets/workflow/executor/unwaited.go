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
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/anypb"

	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

// completeUnwaited handles an activity result for which no waiter is registered
// on this daprd: the daprd that dispatched the activity is another one, as when
// placement moved the key after the dispatch. Kept only in this daprd's memory,
// the result could wait for ever: nothing tells the dispatcher where it is. So
// it is written as a report row, which the dispatcher reads from its own app's
// state, and the answer says so. A nudge stream attached for the key is told at
// once. The row records the dispatches whose nudge streams were attached as the
// result came (see MetadataDispatch): a result with no completion token is
// given only to one of them. A copy is also parked for the waiter of a daprd
// that predates the report row, which takes it on a watch stream, or from the
// handoff when the key moves back to it. The copy is marked rowed (see
// MetadataRowed), so no waiter that reads rows is given it. Such a waiter can
// be the one this result is for while a nudge stream of another dispatch of
// the key is attached, so a copy with a completion token is parked whatever
// streams are, and the waiter's engine checks the token. A copy with no token
// is kept only for a result watcher that waited as the result came (see
// keepCopyLocked): any other waiter, as a later generation's, would take it
// for its own. When the slot holds an earlier result, the copy waits for it
// to free. A copy is kept until something takes it or a retirement hands it
// off, unless the key's dispatcher took its result from the row (see
// dropTaken). There is no forward to the sibling-format key: its
// "<instanceID>/<taskID>" form is older than release 1.19, whose waiters
// register under the same key as this version's.
//
// Must be called with mu held; it releases it.
func (e *executor) completeUnwaited(ctx context.Context, d *internalsv1pb.InternalInvokeResponse, data []byte, received time.Time) (func() bool, *internalsv1pb.InternalInvokeResponse, error) {
	if e.takenLocked(d) {
		// Its dispatcher took this result from the row already (see
		// dropTaken): a repeat, as a worker's duplicate or a retry after a
		// lost answer, is not saved again.
		e.mu.Unlock()
		return nil, headerResponse(map[string]string{MetadataReportRow: headerTrue}), nil
	}
	// A handed-off result came long before, and waited for no one here.
	var dispatches []string
	var watch uint64
	if _, handedOff := handoffsIn(d.GetHeaders()); !handedOff {
		dispatches, watch = e.dispatchesLocked(), e.watchingLocked()
	}
	e.pendingWrites++
	e.mu.Unlock()

	// The row first: a result that is not written fails the call, which the
	// sender retries, and leaves no copy behind. This runs inside the
	// actor's invocation, which a halt waits for, so the write ends when the
	// actor closes. The call then fails as closed, as any call to a closed
	// actor does, so that the sender forwards the result to the key's new
	// owner rather than give it up.
	refused, err := e.writeRow(ctx, data, received, dispatches, true)
	e.mu.Lock()
	if e.closedLocked() {
		// A halt closed the actor while the row was written, and handed off
		// what was parked without this copy. As for any completion that
		// reaches a closed actor, the sender delivers it again, to the key's
		// current actor.
		e.mu.Unlock()
		return nil, nil, targeterrors.NewClosed("executor")
	}
	if err != nil {
		if _, handedOff := handoffsIn(d.GetHeaders()); handedOff {
			// A handoff gives up on a failed call, so the copy is parked
			// all the same, as before report rows, for a waiter that takes
			// parked results.
			log.Warnf("Parking a handed-off result of activity '%s' that was not written to its report row", e.actorID)
			return e.parkCopy(d, 0)
		}
		idle := e.idleLocked() && len(e.completeCh) == 0
		e.mu.Unlock()
		if idle {
			e.tryDeactivate()
		}
		return nil, nil, err
	}

	d.Headers[MetadataRowed] = &internalsv1pb.ListStringValue{Values: []string{headerTrue}}
	_, res, err := e.parkCopy(d, watch)
	if refused {
		res.Headers[MetadataRefused] = &internalsv1pb.ListStringValue{Values: []string{headerTrue}}
	}
	return nil, res, err
}

// parkCopy parks d, the copy of a result that has no waiter on this daprd,
// for the waiter of a daprd that predates report rows, and answers as for a
// report row written. When the slot holds an earlier result, the copy waits
// for it to free; the answer does not. A copy whose result the key's
// dispatcher took from the row is dropped, and so is a copy with no
// completion token that no result watcher waited for as it came: watch is
// the watcher that did, as watchingLocked said then. Must be called with mu
// held, on an actor that has not closed; it releases mu.
func (e *executor) parkCopy(d *internalsv1pb.InternalInvokeResponse, watch uint64) (func() bool, *internalsv1pb.InternalInvokeResponse, error) {
	switch {
	case e.takenLocked(d):
	case !e.keepCopyLocked(d, watch):
	case e.parkLocked(d):
	default:
		e.waiting = append(e.waiting, d)
		go e.parkWhenFree(d, e.slotFreed)
	}
	idle := e.idleLocked() && len(e.completeCh) == 0
	e.mu.Unlock()
	if idle {
		e.tryDeactivate()
	}
	return nil, headerResponse(map[string]string{MetadataReportRow: headerTrue}), nil
}

// parkWhenFree parks d, which waits in e.waiting, once the completeCh slot
// frees. A retirement takes d from e.waiting when it closes the actor, and
// hands it off; dropTaken drops it.
func (e *executor) parkWhenFree(d *internalsv1pb.InternalInvokeResponse, freed chan struct{}) {
	for {
		select {
		case <-freed:
		case <-e.closeCh:
			return
		}
		e.mu.Lock()
		if e.closedLocked() || !slices.Contains(e.waiting, d) {
			e.mu.Unlock()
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

// maxTaken bounds the completion tokens of taken results an actor remembers.
const maxTaken = 16

// TakenRequest returns the request that tells the owner of key that its
// dispatcher took result from the key's report row (MethodTaken), or nil for a
// result with no completion token, whose copies Taken never drops.
func TakenRequest(actorType, key string, result []byte) *internalsv1pb.InternalInvokeRequest {
	token := report.TokenOf(result)
	if token == "" {
		return nil
	}
	return internalsv1pb.
		NewInternalInvokeRequest(MethodTaken).
		WithActor(actorType, key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			MetadataTaskType:   {TaskTypeActivity},
			MetadataTakenToken: {token},
		})
}

// dropTaken drops the copies of a result that the key's dispatcher took from
// its report row: those parked or waiting for the slot that carry its
// completion token. A copy is kept for the waiter of a daprd that predates
// report rows, and none waits for a result that its dispatch's own waiter
// took: a token is its dispatch's, whose waiter is on one daprd. Taking a
// report that does not fit its row takes a ResultTooLarge failure with the
// copy's token. A copy with no token is never dropped: the engine accepts it
// for whichever dispatch of the key waits, so the one that took the report
// may not be the one it is for. It stays until something takes it or a
// retirement hands it off. The token is remembered, so that a copy parked
// after the call, as when the dispatcher read the row before the copy was
// parked, is not kept either.
func (e *executor) dropTaken(req *internalsv1pb.InternalInvokeRequest) {
	v := req.GetMetadata()[MetadataTakenToken].GetValues()
	if len(v) == 0 || v[0] == "" {
		return
	}

	e.mu.Lock()
	if len(e.taken) == maxTaken {
		e.taken = slices.Delete(e.taken, 0, 1)
	}
	e.taken = append(e.taken, v[0])
	waiting := len(e.waiting)
	e.waiting = slices.DeleteFunc(e.waiting, e.takenLocked)
	// The goroutines of the copies dropped from waiting wake and end, rather
	// than hold them until the slot frees.
	wake := len(e.waiting) < waiting
	select {
	case d := <-e.completeCh:
		if e.takenLocked(d) {
			wake = true
		} else {
			e.parkLocked(d)
		}
	default:
	}
	if wake {
		e.slotFreedLocked()
	}
	idle := !e.closedLocked() && e.idleLocked() && len(e.completeCh) == 0 && len(e.watchLock) == 0
	e.mu.Unlock()
	if idle {
		e.tryDeactivate()
	}
}

// takenLocked reports whether d is a copy of an activity result, with a
// completion token, that the key's dispatcher took from its report row. Must
// be called with mu held.
func (e *executor) takenLocked(d *internalsv1pb.InternalInvokeResponse) bool {
	return parkedTaskType(d) == TaskTypeActivity && e.takenTokenLocked(d.GetMessage().GetData().GetValue())
}

// takenTokenLocked reports whether the activity result data carries the
// completion token of a result the key's dispatcher took from its row. Must
// be called with mu held.
func (e *executor) takenTokenLocked(data []byte) bool {
	if len(e.taken) == 0 {
		return false
	}
	token := report.TokenOf(data)
	return token != "" && slices.Contains(e.taken, token)
}

// dispatchesLocked returns the dispatches whose nudge streams are attached.
// Must be called with mu held.
func (e *executor) dispatchesLocked() []string {
	if len(e.streams) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(e.streams))
}

// watchingLocked returns the result watcher of a daprd that predates report
// rows that holds watchLock (see legacyWatch), or 0 for none. Must be called
// with mu held.
func (e *executor) watchingLocked() uint64 {
	if len(e.watchLock) == 0 {
		return 0
	}
	return e.legacyWatch + 1
}

// tokenlessCopy reports whether d is the copy of an activity result written
// to its report row (MetadataRowed) that carries no completion token.
func tokenlessCopy(d *internalsv1pb.InternalInvokeResponse) bool {
	return rowedIn(d.GetHeaders()) && parkedTaskType(d) == TaskTypeActivity &&
		report.TokenOf(d.GetMessage().GetData().GetValue()) == ""
}

// keepCopyLocked reports whether d is parked. A copy with no completion token
// is kept only while the result watcher that waited as its result came, watch,
// still waits: the waiter of a daprd that predates report rows takes such a
// result for whichever dispatch of the key it waits for, so a copy kept for
// a later one could complete a later generation with an earlier one's result,
// as when the key's dispatcher took it from the row. Must be called with mu
// held.
func (e *executor) keepCopyLocked(d *internalsv1pb.InternalInvokeResponse, watch uint64) bool {
	if !tokenlessCopy(d) {
		return true
	}
	return watch != 0 && e.watchingLocked() == watch
}

// dropTokenlessCopiesLocked drops the copies with no completion token, parked
// or waiting for the slot, as the result watcher they were kept for ends (see
// keepCopyLocked). Must be called with mu held.
func (e *executor) dropTokenlessCopiesLocked() {
	waiting := len(e.waiting)
	e.waiting = slices.DeleteFunc(e.waiting, tokenlessCopy)
	wake := len(e.waiting) < waiting
	select {
	case d := <-e.completeCh:
		if tokenlessCopy(d) {
			wake = true
		} else {
			e.parkLocked(d)
		}
	default:
	}
	if wake {
		e.slotFreedLocked()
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
// for the key is told as a response with MetadataReportRow "true", which
// carries the report written, or nothing when the row refused it. It takes
// nothing parked, so it does not take watchLock, which a result watcher of
// an older daprd needs.
func (e *executor) watchNudge(ctx context.Context, req *internalsv1pb.InternalInvokeRequest, stream func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
	var dispatch string
	if v := req.GetMetadata()[MetadataDispatch].GetValues(); len(v) > 0 {
		dispatch = v[0]
	}
	e.mu.Lock()
	e.nudgeWatchers++
	if dispatch != "" {
		if e.streams == nil {
			e.streams = make(map[string]int)
		}
		e.streams[dispatch]++
	}
	// Only the rows written from now on are pushed: one written before is not
	// known to be this dispatch's, as a result its dispatch took already can
	// be. The read the hello asks for finds it.
	seen := e.nudgeGen
	e.mu.Unlock()

	defer func() {
		e.mu.Lock()
		e.nudgeWatchers--
		if dispatch != "" {
			if e.streams[dispatch]--; e.streams[dispatch] <= 0 {
				delete(e.streams, dispatch)
			}
		}
		idle := e.idleLocked() && len(e.completeCh) == 0 && len(e.watchLock) == 0
		e.mu.Unlock()
		if idle {
			e.tryDeactivate()
		}
	}()

	// Every attach says first that the stream is open, which tells the
	// dispatcher, after a reconnect too, to read the row once: a push can be
	// lost as an earlier activation closed, and a report can reach the owner
	// just before its dispatcher's stream does.
	if done, err := stream(headerResponse(map[string]string{MetadataNudgeOpen: headerTrue})); err != nil || done {
		return err
	}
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
			if testNudges() == "none" {
				continue
			}
			if testNudges() == "empty" {
				last = report.Report{}
			}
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

// nudgeResponse is the nudge for a report row write of r: r itself, with
// the dispatches it records, so that the dispatcher has it without reading
// the row.
func nudgeResponse(r report.Report) *internalsv1pb.InternalInvokeResponse {
	res := headerResponse(map[string]string{
		MetadataNudgeOpen: headerTrue,
		MetadataReportRow: headerTrue,
		MetadataSavedMs:   strconv.FormatInt(r.SavedMs, 10),
	})
	if len(r.Dispatches) > 0 {
		res.Headers[MetadataDispatch] = &internalsv1pb.ListStringValue{Values: r.Dispatches}
	}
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

// testNudges is a test-only knob, DAPR_WORKFLOW_TEST_NUDGES, so that a
// dispatcher takes results from report rows: "empty" sends nudges without
// their report, which the dispatcher then reads from the row at once; "none"
// sends none, so that the dispatcher reads rows only on its own checks. Not a
// supported production knob.
var testNudges = sync.OnceValue(func() string { return os.Getenv("DAPR_WORKFLOW_TEST_NUDGES") })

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
		return headerResponse(nil), nil
	}
	data := req.GetMessage().GetData().GetValue()
	// This runs after the actor's invocation ended, which no halt waits
	// for, so the write is not cut short when the actor closes.
	e.mu.Lock()
	if e.takenTokenLocked(data) {
		e.mu.Unlock()
		return headerResponse(map[string]string{MetadataReportRow: headerTrue}), nil
	}
	var dispatches []string
	if _, handedOff := handoffsIn(req.GetMetadata()); !handedOff {
		dispatches = e.dispatchesLocked()
	}
	e.pendingWrites++
	e.mu.Unlock()
	received, _ := receivedOf(req.GetMetadata())
	refused, err := e.writeRow(ctx, data, received, dispatches, false)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	closed := e.closedLocked()
	e.mu.Unlock()
	if closed {
		// The actor closed during the write, so no nudge stream was told of
		// it. The sender delivers the result again, to the key's current
		// actor, which tells its streams.
		return nil, targeterrors.NewClosed("executor")
	}
	headers := map[string]string{MetadataReportRow: headerTrue}
	if refused {
		headers[MetadataRefused] = headerTrue
	}
	return headerResponse(headers), nil
}

// writeRow writes data as a report row, received when received says, for
// the dispatches that waited for it (see report.Report), and nudges the key's
// nudge streams. It reports whether the row refused data, and recorded a
// refusal instead.
// The caller counted it in pendingWrites, which writeRow releases: while it
// runs, the actor neither asks to deactivate nor closes on such a request.
// With endOnClose, the write ends when the actor closes all the same, as a
// halt does, rather than hold up the halt: the call then fails, and the
// sender forwards the result to the key's new owner. A nudge is skipped once
// the actor closed: its streams ended with it, and their dispatchers read
// the row on their next check.
func (e *executor) writeRow(ctx context.Context, data []byte, received time.Time, dispatches []string, endOnClose bool) (bool, error) {
	defer func() {
		e.mu.Lock()
		e.pendingWrites--
		e.mu.Unlock()
	}()
	if failReportRowForTest() {
		log.Warnf("TEST INJECTION: failing the report row write of activity '%s'", e.actorID)
		return false, errors.New("test injection: report row write failed")
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if endOnClose {
		stop := e.onClose(cancel)
		defer stop()
	}
	r, err := e.reports.SaveReport(sctx, e.actorID, data, received, dispatches)
	refused := errors.Is(err, report.ErrRefused)
	if refused {
		// Saved as a refusal, which fails the wait of the key's dispatch so
		// that its activity runs again, whatever the worker does: an older
		// worker drops a report whose call failed. Nudge streams are told,
		// with no report, to read the row.
		log.Warnf("A result of activity '%s', which has no waiter for it on this daprd, did not fit its report row: the dispatch waiting for it runs the activity again", e.actorID)
		r, err = report.Report{}, nil
	}
	if err != nil {
		log.Warnf("Failed to write the report row of activity '%s', which has no waiter for it on this daprd: %v", e.actorID, err)
		return false, err
	}

	e.mu.Lock()
	if !e.closedLocked() {
		e.lastReport = r
		e.nudgeGen++
		close(e.nudged)
		e.nudged = make(chan struct{})
	}
	e.mu.Unlock()
	return refused, nil
}
