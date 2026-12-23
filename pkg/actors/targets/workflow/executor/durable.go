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
	"strconv"
	"time"

	"google.golang.org/grpc/codes"

	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

const (
	// MetadataCompletionToken carries the completion token of a forwarded
	// completion, so the daprd that delivers it can match it to the work
	// item its result ends in.
	MetadataCompletionToken = "completiontoken"

	// MetadataSaved is the response header of a Complete call that waited
	// for the delivered result to be saved: "true" when it was saved, and
	// "false" when it was not. A call that delivered nothing on this daprd,
	// or whose result no work item took, does not set it.
	MetadataSaved = "saved"

	// MetadataReportRow is a response header of Complete: "true" when an
	// activity result with no waiter on this daprd was written as a report
	// row (see the report package) for the daprd that dispatched it. The row
	// is durable, but the workflow does not have the result yet.
	MetadataReportRow = "reportrow"

	// MetadataRefused is a response header of Complete, beside
	// MetadataReportRow: "true" when the result did not fit its report row,
	// which recorded a refusal instead, so that its dispatch runs the
	// activity again.
	MetadataRefused = "refused"

	// MetadataRowed marks the copy of an activity result that was written to
	// its report row (or refused by it), parked for the waiters of daprds
	// that predate report rows, and every handoff of that copy. Waiters that
	// read rows have the result from the row, so such a copy is never given
	// to one, nor written to a row again: a copy without a completion token
	// would be accepted by whichever dispatch of the key waits, as the next
	// generation's after a continue-as-new.
	MetadataRowed = "rowed"

	// MetadataNudge marks a WatchComplete stream that wants to be told when
	// a report row is written for its key: a response with MetadataReportRow
	// "true", which carries the report written and its MetadataSavedMs, or
	// no report when the row refused one, which has the dispatcher read the
	// row. A stream that attaches after a write in the actor's activation
	// gets the last one at once. Daprds that predate it serve the stream as
	// a watch for the result itself.
	MetadataNudge = "nudge"

	// MetadataSavedMs is the save time, in Unix milliseconds, of the report
	// a nudge carries, which tells it apart in its row.
	MetadataSavedMs = "savedms"

	// MetadataDispatch names, on a nudge stream, the dispatch of the key
	// that waits for its result, as the daprd that dispatched it calls it.
	// A report row written while the stream is attached records it (see
	// report.Report.Dispatches), and so does a nudge, which carries the
	// dispatches its report records: a result with no completion token is
	// given only to a dispatch that waited for it as it came.
	MetadataDispatch = "dispatch"

	// MetadataNudgeOpen marks every response on a nudge stream of an owner
	// that writes report rows. Each attach of a stream first sends it alone,
	// with no report, so the dispatcher knows its stream is open, after a
	// reconnect too, and that its owner has nothing parked for it to claim.
	MetadataNudgeOpen = "nudgeopen"

	// MetadataClaimResult marks a Claim that takes only a parked result and
	// leaves a parked cancellation for the waiter it is for. Daprds that
	// predate it serve the claim as before.
	MetadataClaimResult = "claimresult"

	// MetadataTakenToken is the metadata of Taken: the completion token of
	// the result taken.
	MetadataTakenToken = "takentoken"

	// MetadataReceivedMs is the time, in Unix milliseconds, a daprd first
	// received an activity result from its worker. Complete carries it, and
	// so does every forward and handoff of the result, and a report row
	// saves the result with it: a re-save, as of a copy handed off when its
	// actor retired, never makes a result look newer than it is to the age
	// guard of a later dispatch of its key. A completion without it, from a
	// daprd that predates it, counts as received when it arrives.
	MetadataReceivedMs = "receivedms"

	headerTrue = "true"
)

func metadataTrue(md map[string]*internalsv1pb.ListStringValue, key string) bool {
	v, ok := md[key]
	return ok && len(v.GetValues()) > 0 && v.GetValues()[0] == headerTrue
}

// receivedOf returns the time md says its result was first received, and
// whether it says so; the present time when it does not.
func receivedOf(md map[string]*internalsv1pb.ListStringValue) (time.Time, bool) {
	if v := md[MetadataReceivedMs].GetValues(); len(v) > 0 {
		if ms, err := strconv.ParseInt(v[0], 10, 64); err == nil {
			return time.UnixMilli(ms), true
		}
	}
	return time.Now(), false
}

func headerResponse(headers map[string]string) *internalsv1pb.InternalInvokeResponse {
	res := &internalsv1pb.InternalInvokeResponse{
		Status:  &internalsv1pb.Status{Code: int32(codes.OK)},
		Headers: make(map[string]*internalsv1pb.ListStringValue, len(headers)),
	}
	for k, v := range headers {
		res.Headers[k] = &internalsv1pb.ListStringValue{Values: []string{v}}
	}
	return res
}

func completionTokenOf(req *internalsv1pb.InternalInvokeRequest) string {
	if v, ok := req.GetMetadata()[MetadataCompletionToken]; ok && len(v.GetValues()) > 0 {
		return v.GetValues()[0]
	}
	return ""
}

// deliverDurably runs run, which hands a completion to its waiter on this
// daprd, and then waits for the result to be saved when a work item took
// it. The answer carries MetadataSaved, so the daprd that forwarded the
// completion answers the worker as if it had delivered it itself. An
// activity work item hands over a Durable only when its worker advertised
// WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE, so other activity completions are
// answered at once.
func (e *executor) deliverDurably(ctx context.Context, req *internalsv1pb.InternalInvokeRequest, run func() bool) (*internalsv1pb.InternalInvokeResponse, error) {
	if e.durables == nil {
		if !run() {
			return e.rejected(ctx, req)
		}
		return headerResponse(nil), nil
	}

	receipt := e.durables.Expect(taskTypeOf(req, e.actorID), e.actorID, completionTokenOf(req))
	accepted := run()
	durable := receipt.Close()
	if !accepted {
		return e.rejected(ctx, req)
	}
	if durable == nil {
		return headerResponse(nil), nil
	}

	// A save that settled as ctx ended is still reported.
	select {
	case <-durable.Done():
	default:
		select {
		case <-durable.Done():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	return headerResponse(map[string]string{MetadataSaved: strconv.FormatBool(durable.Err() == nil)}), nil
}
