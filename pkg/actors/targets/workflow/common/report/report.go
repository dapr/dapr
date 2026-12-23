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

// Package report keeps an activity result that reached a daprd with no
// waiter for it, as when placement moved the activity's key after the
// dispatch. The result is saved as a row in the state of the activity actor
// of its key, in the activity's own app, where the daprd that dispatched the
// activity reads it and hands it to its waiter.
package report

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	contribstate "github.com/dapr/components-contrib/state"
	"github.com/dapr/dapr/pkg/actors"
	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/state"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.actors.targets.workflow.report")

const stateKey = "report"

const opTimeout = 10 * time.Second

// Row holds the last reports saved for one activity key, oldest first. It is
// stored as an internalsv1pb.ActivityReportRow; fields of a stored row that
// this version does not know are kept when it rewrites the row.
type Row struct {
	Reports []Report
	// Refusals are the reports of the key that were not saved, oldest
	// first: those that did not fit beside Reports (see SaveReport), and
	// every report with no completion token (see SaveMiss).
	Refusals []Refusal

	version uint32
	unknown protoreflect.RawFields
}

// Report is one saved report: the ActivityResponse as the worker sent it,
// and its time (see SavedAt).
type Report struct {
	Response []byte
	SavedMs  int64

	unknown protoreflect.RawFields
}

// SavedAt is when a daprd first received the report from its worker
// (executor.MetadataReceivedMs), or when it was saved if its sender sent no
// such time. A re-save keeps the later of the two.
func (r Report) SavedAt() time.Time {
	return time.UnixMilli(r.SavedMs)
}

// Refusal is a report that its row did not save: the time of the refused
// report, as SavedAt, and the completion token it carried, which names its
// dispatch ("" when it carried none, as every report SaveMiss records), as
// RefusalToken records it.
type Refusal struct {
	At    time.Time
	Token string

	unknown protoreflect.RawFields
}

// maxRefusals bounds the refusals a row keeps. A dispatch removes the ones
// that predate it as it reads the row (see Prune), so they are few.
const maxRefusals = 16

// maxRefusalToken bounds the completion token a refusal keeps (see
// RefusalToken), so that the refusals of a row, which fits does not count,
// stay within the room rowBytes leaves below a store's item limit.
const maxRefusalToken = 256

// RefusalToken returns token as a refusal records it: as it is, or its
// SHA-256 when it is longer than maxRefusalToken bytes.
func RefusalToken(token string) string {
	if len(token) <= maxRefusalToken {
		return token
	}
	sum := sha256.Sum256([]byte(token))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// rowVersion is the version of the rows this version writes.
const rowVersion = 1

// Encode returns row in its stored form.
func Encode(row Row) ([]byte, error) {
	pb := &internalsv1pb.ActivityReportRow{Version: max(row.version, rowVersion)}
	for _, r := range row.Reports {
		rp := &internalsv1pb.ActivityReport{Response: r.Response, Saved: timestamppb.New(r.SavedAt())}
		if len(r.unknown) > 0 {
			rp.ProtoReflect().SetUnknown(r.unknown)
		}
		pb.Reports = append(pb.Reports, rp)
	}
	for _, r := range row.Refusals {
		rp := &internalsv1pb.ActivityReportRefusal{Refused: timestamppb.New(r.At), CompletionToken: r.Token}
		if len(r.unknown) > 0 {
			rp.ProtoReflect().SetUnknown(r.unknown)
		}
		pb.Refusals = append(pb.Refusals, rp)
	}
	if len(row.unknown) > 0 {
		pb.ProtoReflect().SetUnknown(row.unknown)
	}
	return proto.Marshal(pb)
}

// Decode reads a row in its stored form.
func Decode(b []byte) (Row, error) {
	var pb internalsv1pb.ActivityReportRow
	if err := proto.Unmarshal(b, &pb); err != nil {
		return Row{}, err
	}
	if pb.GetVersion() == 0 {
		return Row{}, errors.New("not a report row")
	}
	row := Row{version: pb.GetVersion()}
	for _, rp := range pb.GetRefusals() {
		r := Refusal{At: rp.GetRefused().AsTime(), Token: rp.GetCompletionToken()}
		if u := rp.ProtoReflect().GetUnknown(); len(u) > 0 {
			r.unknown = u
		}
		row.Refusals = append(row.Refusals, r)
	}
	if u := pb.ProtoReflect().GetUnknown(); len(u) > 0 {
		row.unknown = u
	}
	for _, rp := range pb.GetReports() {
		r := Report{Response: rp.GetResponse(), SavedMs: rp.GetSaved().AsTime().UnixMilli()}
		if u := rp.ProtoReflect().GetUnknown(); len(u) > 0 {
			r.unknown = u
		}
		row.Reports = append(row.Reports, r)
	}
	return row, nil
}

// ErrRefused is returned by Save when the report did not fit beside the
// reports its row holds, none of which may be dropped yet, and the row
// records its refusal instead (Row.Refusals). The refusal is saved: the
// dispatch it belongs to fails its wait, and its activity runs again.
var ErrRefused = errors.New("the report did not fit its row, which records the refusal instead")

// ResultTooLargeErrorType is the error type of the failure saved in place of
// a result too large for any row, as a worker reports a result too large to
// send.
const ResultTooLargeErrorType = "ResultTooLarge"

// AbandonAge is how long after its time a report may be dropped although no
// dispatch took it: to make room in its row (see makeRoom), or by a dispatch's
// prune of a row that has room (see Row.Crowded).
const AbandonAge = time.Hour

// rowReports bounds the reports a row keeps. A key gets more than one report
// when a result is reported again, or when a superseded dispatch reports
// late: keeping a few, not only the newest, lets the dispatcher find its own
// result among them, as the engine discards the others by their token.
const rowReports = 4

// rowBytes bounds the size of the results a row keeps: stores limit the size
// of an item, and a row of two large results could exceed it where one does
// not. It leaves room for the key and the other attributes of an item within
// the 400 KB of DynamoDB, the lowest such limit.
const rowBytes = 384 * 1024

type Store struct {
	actors    actors.Interface
	actorType string
}

// New returns the store of report rows of the activity actor type. Rows have
// no TTL: a purge of their workflow deletes them. A first write could not
// tell an expired row from none on a store that hides expired items but
// keeps them, as Oracle does, and would fail on it for good.
func New(a actors.Interface, activityActorType string) *Store {
	return &Store{actors: a, actorType: activityActorType}
}

func (s *Store) state(ctx context.Context) (state.Interface, error) {
	return s.actors.State(ctx)
}

// writeAttempts bounds the read-then-write rounds of SaveReport that a
// concurrent write of the same row can cost.
const writeAttempts = 3

// SaveReport adds response, first received at received, to the row of the
// activity actor actorID, and returns the report as the row holds it. A report
// that does not fit beside the ones the row holds is not saved: no stored
// report is dropped for it, so a genuine result is never lost to a late stale
// one, nor to a newer one. The row records the refusal instead, and SaveReport
// returns ErrRefused. A result larger than any row may hold is saved as its
// failure, of type ResultTooLargeErrorType, so that the workflow sees the task
// fail rather than run it again and again. The report keeps received as its
// time. The write is conditional on the row the read found (every
// transactional state store in components-contrib honours the first-write
// option in a transaction), so two daprds writing at once, as the key's former
// and new owner can during a move, cannot overwrite each other's reports.
func (s *Store) SaveReport(ctx context.Context, actorID string, response []byte, received time.Time) (Report, error) {
	if len(response) > rowBytes {
		response = tooLargeResponse(response)
	}
	var err error
	for range writeAttempts {
		var cur *Row
		var etag *string
		cur, etag, err = s.Load(ctx, actorID)
		if err != nil {
			return Report{}, err
		}
		var row Row
		if cur != nil {
			row = *cur
		}
		// The same report again, as a retried call, a handoff or a later
		// dispatch of a deterministic tokenless activity sends it, is kept
		// once, so that repeats cannot push other reports out of the row,
		// with the later of its receive times: a dispatcher reads only
		// reports received since its dispatch, and a re-save of an old copy
		// does not make it look new.
		report := Report{Response: response, SavedMs: received.UnixMilli()}
		others := slices.DeleteFunc(slices.Clone(row.Reports), func(r Report) bool {
			if !bytes.Equal(r.Response, response) {
				return false
			}
			report.SavedMs = max(report.SavedMs, r.SavedMs)
			return true
		})
		now := time.Now()
		kept, ok := makeRoom(others, len(response), now)
		if !ok {
			row.Refusals = addRefusal(row.Refusals, Refusal{At: time.UnixMilli(report.SavedMs), Token: RefusalToken(TokenOf(response))})
			if err = s.upsert(ctx, actorID, row, etag); err == nil {
				return Report{}, ErrRefused
			}
		} else {
			kept = append(kept, report)
			slices.SortStableFunc(kept, func(a, b Report) int { return cmp.Compare(a.SavedMs, b.SavedMs) })
			row.Reports = kept
			if err = s.upsert(ctx, actorID, row, etag); err == nil {
				return report, nil
			}
		}
		var etagErr *contribstate.ETagError
		if errors.As(err, &etagErr) && etagErr.Kind() == contribstate.ETagMismatch {
			continue
		}
		if etag == nil {
			// PostgreSQL, CockroachDB and Oracle fail a first write to a key
			// that exists with a plain error, not an ETag mismatch: a row
			// written since the read makes it the same conflict.
			if now, _, lerr := s.Load(ctx, actorID); lerr == nil && now != nil {
				continue
			}
		}
		return Report{}, err
	}
	return Report{}, err
}

func (s *Store) upsert(ctx context.Context, actorID string, row Row, etag *string) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	value, err := Encode(row)
	if err != nil {
		return err
	}
	return st.TransactionalStateOperation(ctx, true, &actorsapi.TransactionalRequest{
		ActorType: s.actorType,
		ActorID:   actorID,
		Operations: []actorsapi.TransactionalOperation{{
			Operation: actorsapi.Upsert,
			Request: actorsapi.TransactionalUpsert{
				Key:   stateKey,
				Value: value,
				ETag:  etag,
				// A row's first write too must not overwrite one written at
				// the same time.
				FirstWrite: true,
			},
		}},
	}, false)
}

// Load returns the row of the activity actor actorID and its ETag. The row is
// nil when there is none, or when it cannot be decoded, which a later Save
// replaces.
func (s *Store) Load(ctx context.Context, actorID string) (*Row, *string, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	st, err := s.state(ctx)
	if err != nil {
		return nil, nil, err
	}
	res, err := st.Get(ctx, &actorsapi.GetStateRequest{
		ActorType: s.actorType,
		ActorID:   actorID,
		Key:       stateKey,
	}, false)
	if err != nil {
		return nil, nil, err
	}
	if res == nil || len(res.Data) == 0 {
		return nil, nil, nil
	}
	row, err := Decode(res.Data)
	if err != nil {
		log.Warnf("Ignoring an undecodable report row of activity actor '%s': %v", actorID, err)
		return nil, res.ETag, nil
	}
	return &row, res.ETag, nil
}

// SaveMiss records, in the row of the activity actor actorID, a report with
// no completion token that the key's owner received at received, as a
// refusal with no token: the report itself is never saved. The engine takes
// a result with no token for whichever dispatch of the key waits, so a saved
// one could be read by a later dispatch, as the next generation's after a
// continue-as-new. The owner gives such a result only to the dispatches
// waiting on it as it comes; the refusal tells a dispatch that may have
// missed it to run its activity again.
func (s *Store) SaveMiss(ctx context.Context, actorID string, received time.Time) error {
	var err error
	for range writeAttempts {
		var cur *Row
		var etag *string
		cur, etag, err = s.Load(ctx, actorID)
		if err != nil {
			return err
		}
		var row Row
		if cur != nil {
			row = *cur
		}
		row.Refusals = addRefusal(row.Refusals, Refusal{At: time.UnixMilli(received.UnixMilli())})
		if err = s.upsert(ctx, actorID, row, etag); err == nil {
			return nil
		}
		var etagErr *contribstate.ETagError
		if errors.As(err, &etagErr) && etagErr.Kind() == contribstate.ETagMismatch {
			continue
		}
		if etag == nil {
			if now, _, lerr := s.Load(ctx, actorID); lerr == nil && now != nil {
				continue
			}
		}
		return err
	}
	return err
}

// Remove takes report out of the row of the activity actor actorID, once the
// dispatch it was delivered to took it. The other reports stay: they can be
// another dispatch's. A report written meanwhile is kept, as the write is
// conditional on the row the read found. A row left with no reports is kept,
// empty, not deleted: a store that numbers a key's versions from one again
// after a delete, as Redis does, would give a later row the ETag of the
// deleted one, and a write conditional on the deleted row would then
// overwrite the later one. A purge deletes it.
func (s *Store) Remove(ctx context.Context, actorID string, report Report) error {
	return s.rewrite(ctx, actorID, func(row *Row) bool {
		n := len(row.Reports)
		row.Reports = slices.DeleteFunc(slices.Clone(row.Reports), func(r Report) bool {
			return r.SavedMs == report.SavedMs && bytes.Equal(r.Response, report.Response)
		})
		return len(row.Reports) != n
	})
}

// RemoveRefusal takes refusal out of the row of the activity actor actorID,
// once the dispatch it belongs to failed its wait on it, so that the dispatch
// that runs the activity again does not fail on it too. The rest of the row
// stays, and a write meanwhile is kept, as the write is conditional on the
// row the read found.
func (s *Store) RemoveRefusal(ctx context.Context, actorID string, refusal Refusal) error {
	return s.rewrite(ctx, actorID, func(row *Row) bool {
		n := len(row.Refusals)
		row.Refusals = slices.DeleteFunc(slices.Clone(row.Refusals), func(r Refusal) bool {
			return r.At.Equal(refusal.At) && r.Token == refusal.Token
		})
		return len(row.Refusals) != n
	})
}

// Prune takes out of the row of the activity actor actorID the reports saved,
// and the refusals made, before before: a dispatch that read its row prunes
// what predates it (by the clock skew it allows), which belongs to earlier
// dispatches, so that a row they filled makes room for its own report.
func (s *Store) Prune(ctx context.Context, actorID string, before time.Time) error {
	return s.rewrite(ctx, actorID, func(row *Row) bool {
		n, m := len(row.Reports), len(row.Refusals)
		row.Reports = slices.DeleteFunc(slices.Clone(row.Reports), func(r Report) bool { return r.SavedAt().Before(before) })
		row.Refusals = slices.DeleteFunc(slices.Clone(row.Refusals), func(r Refusal) bool { return r.At.Before(before) })
		return len(row.Reports) != n || len(row.Refusals) != m
	})
}

// rewrite applies change to the row of the activity actor actorID and writes
// it, conditional on the row read, when change reports that it changed it.
// The fields of a later version stay.
func (s *Store) rewrite(ctx context.Context, actorID string, change func(*Row) bool) error {
	var err error
	for range writeAttempts {
		var cur *Row
		var etag *string
		cur, etag, err = s.Load(ctx, actorID)
		if err != nil || cur == nil {
			return err
		}
		row := *cur
		if !change(&row) {
			return nil
		}
		err = s.upsert(ctx, actorID, row, etag)
		var etagErr *contribstate.ETagError
		if !errors.As(err, &etagErr) || etagErr.Kind() != contribstate.ETagMismatch {
			return err
		}
	}
	return err
}

// addRefusal records refusal, in place of an earlier one with the same
// non-empty token, and keeps the newest maxRefusals. Tokenless refusals can be
// different dispatches', so each one stays.
func addRefusal(refusals []Refusal, refusal Refusal) []Refusal {
	refusals = slices.DeleteFunc(slices.Clone(refusals), func(r Refusal) bool { return r.Token != "" && r.Token == refusal.Token })
	refusals = append(refusals, refusal)
	if n := len(refusals); n > maxRefusals {
		refusals = refusals[n-maxRefusals:]
	}
	return refusals
}

// TokenOf returns the completion token of the ActivityResponse response,
// or "" when it has none or is not one.
func TokenOf(response []byte) string {
	var resp protos.ActivityResponse
	if proto.Unmarshal(response, &resp) != nil {
		return ""
	}
	return resp.GetCompletionToken()
}

// tooLargeResponse returns, in place of a result larger than any row may
// hold, the failure of the same task, with the same completion token, that a
// worker reports for a result too large to send.
func tooLargeResponse(response []byte) []byte {
	var resp protos.ActivityResponse
	if proto.Unmarshal(response, &resp) != nil {
		return response
	}
	failed, err := proto.Marshal(&protos.ActivityResponse{
		InstanceId:      resp.GetInstanceId(),
		TaskId:          resp.GetTaskId(),
		CompletionToken: resp.GetCompletionToken(),
		FailureDetails: &protos.TaskFailureDetails{
			ErrorType:    ResultTooLargeErrorType,
			ErrorMessage: fmt.Sprintf("the task's response is too large to keep for the daprd that dispatched it: %d bytes, more than %d", len(response), rowBytes),
		},
	})
	if err != nil {
		return response
	}
	return failed
}

// Delete removes the row of the activity actor actorID, conditional on etag
// when there is one, so a report saved after the read is kept.
func (s *Store) Delete(ctx context.Context, actorID string, etag *string) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	return st.TransactionalStateOperation(ctx, true, &actorsapi.TransactionalRequest{
		ActorType: s.actorType,
		ActorID:   actorID,
		Operations: []actorsapi.TransactionalOperation{{
			Operation: actorsapi.Delete,
			Request:   actorsapi.TransactionalDelete{Key: stateKey, ETag: etag},
		}},
	}, false)
}

// makeRoom returns the stored reports to keep beside a new report of size
// bytes, and whether it fits beside them: within rowReports and rowBytes. A
// stored report is never dropped to make room, as the dispatch it is for may
// not have read it yet, unless it was saved more than AbandonAge ago: every
// waiting dispatch reads its row within about 10 minutes of a save (see
// orphans.go), so such a report was read and left, as another dispatch's, or
// its dispatch is gone. Without that, a stale report would refuse its key's
// genuine results until a purge.
func makeRoom(reports []Report, size int, now time.Time) ([]Report, bool) {
	if fits(reports, size) {
		return reports, true
	}
	reports = slices.DeleteFunc(slices.Clone(reports), func(r Report) bool {
		return r.SavedAt().Before(now.Add(-AbandonAge))
	})
	return reports, fits(reports, size)
}

// Crowded reports whether row needs the room of entries that no waiting
// dispatch is known to want: it records a refusal, or it has no room for
// another report as large as its largest.
func (r Row) Crowded() bool {
	if len(r.Refusals) > 0 {
		return true
	}
	largest := 1
	for _, rep := range r.Reports {
		largest = max(largest, len(rep.Response))
	}
	return !fits(r.Reports, largest)
}

func fits(reports []Report, size int) bool {
	if len(reports) >= rowReports {
		return false
	}
	total := size
	for _, r := range reports {
		total += len(r.Response)
	}
	return total <= rowBytes
}

// LocalTaskIDs returns the IDs of the tasks in history that were scheduled on
// the app appID itself: those whose report rows live in its activity actors'
// state.
func LocalTaskIDs(history []*protos.HistoryEvent, appID string) []int32 {
	var ids []int32
	for _, e := range history {
		if e.GetTaskScheduled() == nil {
			continue
		}
		if target := e.GetRouter().GetTargetAppID(); target != "" && target != appID {
			continue
		}
		ids = append(ids, e.GetEventId())
	}
	return ids
}
