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

package report_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report/reporttest"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api/protos"
)

const actorType = "dapr.internal.default.app.activity"

func TestSaveLoadDelete(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)

	row, _, err := s.Load(t.Context(), "wf::1::0")
	require.NoError(t, err)
	assert.Nil(t, row)

	require.NoError(t, save(t, s, "wf::1::0", []byte("result")))
	row, etag, err := s.Load(t.Context(), "wf::1::0")
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, []byte("result"), row.Reports[0].Response)
	assert.WithinDuration(t, time.Now(), row.Reports[0].SavedAt(), time.Minute)

	require.NoError(t, s.Delete(t.Context(), "wf::1::0", etag))
	row, _, err = s.Load(t.Context(), "wf::1::0")
	require.NoError(t, err)
	assert.Nil(t, row)
}

// A row keeps up to rowReports reports, oldest first, so neither a newer
// genuine result nor an older one is lost to another report. One more is
// refused, and the row stays as it was.
func TestSaveKeepsLastReports(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)

	st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{{Response: []byte("older"), SavedMs: time.Now().Add(-10 * time.Minute).UnixMilli()}}})
	require.NoError(t, save(t, s, "k", []byte("newer")))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, []byte("older"), row.Reports[0].Response)
	assert.Equal(t, []byte("newer"), row.Reports[1].Response)

	for _, r := range []string{"a", "b"} {
		require.NoError(t, save(t, s, "k", []byte(r)))
	}
	require.ErrorIs(t, save(t, s, "k", []byte("c")), report.ErrRefused)
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 4)
	require.Len(t, row.Refusals, 1, "the refusal is recorded")
	assert.WithinDuration(t, time.Now(), row.Refusals[0].At, time.Minute)
	assert.Equal(t, []byte("older"), row.Reports[0].Response)
	assert.Equal(t, []byte("b"), row.Reports[3].Response)
}

// A report saved more than rowAbandonAge ago was read and left, or its
// dispatch is gone: it makes room for a new one.
func TestSaveDropsAbandonedForRoom(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	now := time.Now()
	st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{
		{Response: []byte("abandoned"), SavedMs: now.Add(-2 * time.Hour).UnixMilli()},
		{Response: []byte("a"), SavedMs: now.Add(-time.Minute).UnixMilli()},
		{Response: []byte("b"), SavedMs: now.Add(-time.Minute).UnixMilli() + 1},
		{Response: []byte("c"), SavedMs: now.Add(-time.Minute).UnixMilli() + 2},
	}})
	require.NoError(t, save(t, s, "k", []byte("new")))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	kept := make([]string, 0, len(row.Reports))
	for _, r := range row.Reports {
		kept = append(kept, string(r.Response))
	}
	assert.Equal(t, []string{"a", "b", "c", "new"}, kept)
}

// A result that does not fit beside the one its row holds is not saved in its
// place: a large genuine result waiting for its dispatcher is not lost to a
// later stale report of the same key. The row records the refusal instead,
// which fails the wait of a dispatch waiting since, whatever the worker does
// with its failed report.
func TestSaveRefusesRatherThanEvicts(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	genuine := make([]byte, 300*1024)
	require.NoError(t, save(t, s, "k", genuine))

	stale := func(token string) []byte {
		b, err := proto.Marshal(&protos.ActivityResponse{InstanceId: "wf", Result: wrapperspb.String(string(make([]byte, 100*1024))), CompletionToken: token})
		require.NoError(t, err)
		return b
	}
	require.ErrorIs(t, save(t, s, "k", stale("t1")), report.ErrRefused)
	require.ErrorIs(t, save(t, s, "k", stale("t2")), report.ErrRefused)
	require.ErrorIs(t, save(t, s, "k", stale("t1")), report.ErrRefused, "again: one refusal per token")
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, genuine, row.Reports[0].Response)
	require.Len(t, row.Refusals, 2)
	assert.Equal(t, "t2", row.Refusals[0].Token)
	assert.Equal(t, "t1", row.Refusals[1].Token)

	require.NoError(t, s.RemoveRefusal(t.Context(), "k", report.Refusal{At: time.Now(), Token: "t1"}), "a refusal of another time stays")
	require.NoError(t, s.RemoveRefusal(t.Context(), "k", row.Refusals[0]))
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Refusals, 1)
	assert.Equal(t, "t1", row.Refusals[0].Token)
	assert.Len(t, row.Reports, 1)
}

// Prune takes out the reports saved and the refusals made before its cutoff,
// which belong to dispatches earlier than the one that read the row, and
// keeps the rest of the row.
func TestPrune(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	cutoff := time.Now()
	st.Put(actorType, "k", "report", report.Row{
		Reports: []report.Report{
			{Response: []byte("earlier"), SavedMs: cutoff.Add(-time.Second).UnixMilli()},
			{Response: []byte("later"), SavedMs: cutoff.Add(time.Second).UnixMilli()},
		},
		Refusals: []report.Refusal{
			{At: time.UnixMilli(cutoff.Add(-time.Second).UnixMilli()), Token: "earlier"},
			{At: time.UnixMilli(cutoff.Add(time.Second).UnixMilli()), Token: "later"},
		},
	})
	require.NoError(t, s.Prune(t.Context(), "k", cutoff))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, []byte("later"), row.Reports[0].Response)
	require.Len(t, row.Refusals, 1)
	assert.Equal(t, "later", row.Refusals[0].Token)
}

// A result larger than any row may hold is saved as its failure, of type
// ResultTooLarge, for the same task and completion token, as a worker reports
// a result too large to send: the workflow sees the task fail, rather than
// run it again and again.
func TestSaveTooLargeBecomesFailure(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	big, err := proto.Marshal(&protos.ActivityResponse{
		InstanceId:      "wf",
		TaskId:          3,
		Result:          wrapperspb.String(string(make([]byte, 500*1024))),
		CompletionToken: "tok",
	})
	require.NoError(t, err)

	saved, err := s.SaveReport(t.Context(), "k", big, time.Now())
	require.NoError(t, err)
	assert.Less(t, len(saved.Response), 1024)
	var resp protos.ActivityResponse
	require.NoError(t, proto.Unmarshal(saved.Response, &resp))
	assert.Equal(t, "wf", resp.GetInstanceId())
	assert.Equal(t, int32(3), resp.GetTaskId())
	assert.Equal(t, "tok", resp.GetCompletionToken())
	assert.Nil(t, resp.GetResult())
	assert.Equal(t, report.ResultTooLargeErrorType, resp.GetFailureDetails().GetErrorType())

	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, saved.Response, row.Reports[0].Response)
}

// A delete with the ETag of an earlier read keeps a row written after it.
func TestDeleteKeepsNewerRow(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)

	require.NoError(t, save(t, s, "k", []byte("first")))
	_, etag, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{{Response: []byte("second"), SavedMs: time.Now().UnixMilli()}}})

	require.Error(t, s.Delete(t.Context(), "k", etag))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Equal(t, []byte("second"), row.Reports[0].Response)
}

// Rows have no TTL: a purge deletes them (see New).
func TestSaveNoTTL(t *testing.T) {
	st := reporttest.New()
	require.NoError(t, save(t, report.New(st.Actors(), actorType), "a", []byte("x")))
	require.Len(t, st.Metas, 1)
	assert.Empty(t, st.Metas[0])
}

// An undecodable row reads as none, and a save replaces it.
func TestUndecodableRow(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	st.Put(actorType, "k", "report", "not a row")

	row, etag, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Nil(t, row)
	assert.NotNil(t, etag)

	require.NoError(t, save(t, s, "k", []byte("x")))
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Equal(t, []byte("x"), row.Reports[0].Response)
}

func TestSaveError(t *testing.T) {
	st := reporttest.New()
	st.Fail = errors.New("store down")
	require.ErrorContains(t, save(t, report.New(st.Actors(), actorType), "k", []byte("x")), "store down")
}

// A row keeps reports only while they fit in its size bound; nothing stored
// is dropped for one that does not fit.
func TestSaveBoundsRowSize(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	big := make([]byte, 300*1024)

	require.NoError(t, save(t, s, "k", big))
	require.NoError(t, save(t, s, "k", big))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Len(t, row.Reports, 1, "two large results do not fit one row")

	require.NoError(t, save(t, s, "k", []byte("small")))
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, []byte("small"), row.Reports[1].Response)

	huge := make([]byte, 2*1024*1024)
	require.ErrorIs(t, save(t, s, "k", huge), report.ErrRefused)
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Len(t, row.Reports, 2, "nothing stored is dropped for it")
	require.ErrorIs(t, save(t, s, "other", huge), report.ErrRefused, "not a result, so not kept as its failure")
}

// Two daprds writing a key's first row at once, as the former and the new
// owner can during a move, both keep their report: the first write is
// insert-only, and the loser reads the row and adds to it.
func TestSaveConcurrentFirstWrite(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	st.BeforeWrite = func() {
		st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{{Response: []byte("other owner"), SavedMs: time.Now().UnixMilli()}}})
	}

	require.NoError(t, save(t, s, "k", []byte("mine")))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	got := []string{string(row.Reports[0].Response), string(row.Reports[1].Response)}
	assert.ElementsMatch(t, []string{"other owner", "mine"}, got)
}

// The same report again, as a retried call sends it, is kept once, so that
// repeats cannot push other reports out of the row.
func TestSaveKeepsRepeatOnce(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	require.NoError(t, save(t, s, "k", []byte("other")))
	for range 6 {
		require.NoError(t, save(t, s, "k", []byte("again")))
	}
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, []byte("other"), row.Reports[0].Response)
}

// Remove takes out only the given report, and keeps a report written in
// between. A row left with no reports is kept, with its version.
func TestRemove(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	require.NoError(t, save(t, s, "k", []byte("a")))
	require.NoError(t, save(t, s, "k", []byte("b")))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	a, b := row.Reports[0], row.Reports[1]

	st.BeforeWrite = func() {
		st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{a, b, {Response: []byte("c"), SavedMs: time.Now().UnixMilli()}}})
	}
	require.NoError(t, s.Remove(t.Context(), "k", a))
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, []byte("b"), row.Reports[0].Response)
	assert.Equal(t, []byte("c"), row.Reports[1].Response)

	require.NoError(t, s.Remove(t.Context(), "k", row.Reports[0]))
	require.NoError(t, s.Remove(t.Context(), "k", row.Reports[1]))
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.NotNil(t, row, "a row left with no reports is kept")
	assert.Empty(t, row.Reports)
	require.NoError(t, s.Remove(t.Context(), "k", a), "removing what the row does not hold is not an error")
	require.NoError(t, s.Delete(t.Context(), "k", nil))
	require.NoError(t, s.Remove(t.Context(), "k", a), "removing from no row is not an error")
}

// Removing a row's last report keeps the row, so its versions go on: on a
// store that numbers a key's versions from one again after a delete, as
// Redis does, a deleted row's ETag would come back with the next row, and a
// write conditional on the deleted row would overwrite that one.
func TestRemoveLastKeepsVersions(t *testing.T) {
	st := reporttest.New()
	st.PerKeyETags = true
	s := report.New(st.Actors(), actorType)
	require.NoError(t, save(t, s, "k", []byte("taken")))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	taken := row.Reports[0]

	// A save that read the row before the last report was removed writes
	// after a later dispatch's report started the row again.
	st.BeforeWrite = func() {
		require.NoError(t, s.Remove(t.Context(), "k", taken))
		require.NoError(t, save(t, s, "k", []byte("later")))
	}
	require.NoError(t, save(t, s, "k", []byte("late")))

	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	kept := make([]string, 0, len(row.Reports))
	for _, r := range row.Reports {
		kept = append(kept, string(r.Response))
	}
	assert.ElementsMatch(t, []string{"later", "late"}, kept)
}

// A row is stored at about the size of the results it holds, as the history
// stores them: a store that admits a result in the history admits it in a
// row.
func TestRowStoredSize(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	result := make([]byte, 300*1024)
	require.NoError(t, save(t, s, "k", result))
	assert.LessOrEqual(t, len(st.Raw(actorType, "k", "report")), len(result)+32)

	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, result, row.Reports[0].Response)
}

// Two results that each fit an item do not together: the second is refused.
func TestSaveBoundsRowTotal(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	first := make([]byte, 200*1024)
	second := make([]byte, 200*1024)
	second[0] = 1
	require.NoError(t, save(t, s, "k", first))
	require.ErrorIs(t, save(t, s, "k", second), report.ErrRefused)
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, first, row.Reports[0].Response)
}

// A report is saved with the time it was first received, not the time of the
// save: a copy saved again long after, as when an actor that kept it retired
// and handed it off, is not newer than it is to the age guard of a later
// dispatch of its key. The row stays in the order of those times.
func TestSaveKeepsReceiveTime(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	now := time.Now()
	st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{
		{Response: []byte("newer"), SavedMs: now.Add(-time.Minute).UnixMilli()},
	}})

	received := now.Add(-10 * time.Minute)
	r, err := s.SaveReport(t.Context(), "k", []byte("old copy"), received)
	require.NoError(t, err)
	assert.Equal(t, received.UnixMilli(), r.SavedMs)
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, r, row.Reports[0])
	assert.Equal(t, []byte("newer"), row.Reports[1].Response)
}

// A report received again is kept once, with the later of its receive times:
// a later dispatch of a deterministic activity whose worker sends no token
// reports the same bytes, and its dispatcher reads only reports received since
// its dispatch; an old copy of them saved again does not make them older.
func TestSaveRepeatSavedAnew(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	old := time.Now().Add(-time.Hour).UnixMilli()
	st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{
		{Response: []byte("same"), SavedMs: old},
		{Response: []byte("other"), SavedMs: old + 1},
	}})

	r, err := s.SaveReport(t.Context(), "k", []byte("same"), time.Now())
	require.NoError(t, err)
	assert.Greater(t, r.SavedMs, old+1)
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, []byte("other"), row.Reports[0].Response)
	assert.Equal(t, r, row.Reports[1])

	again, err := s.SaveReport(t.Context(), "k", []byte("same"), time.UnixMilli(old))
	require.NoError(t, err)
	assert.Equal(t, r.SavedMs, again.SavedMs, "the later receive time stays")
}

// A row written by a later version, with a field and a version this one does
// not know, keeps both when this version rewrites it: an older daprd taking a
// report from the row, or adding one, does not strip what a newer one wrote.
func TestRowKeepsUnknownFields(t *testing.T) {
	newer := &internalsv1pb.ActivityReportRow{
		Version: 2,
		Reports: []*internalsv1pb.ActivityReport{{Response: []byte("a"), Saved: timestamppb.New(time.UnixMilli(1000))}},
	}
	b, err := proto.Marshal(newer)
	require.NoError(t, err)
	b = protowire.AppendTag(b, 9, protowire.BytesType)
	b = protowire.AppendBytes(b, []byte("from a later version"))

	row, err := report.Decode(b)
	require.NoError(t, err)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, int64(1000), row.Reports[0].SavedMs)
	row.Reports = append(row.Reports, report.Report{Response: []byte("b"), SavedMs: 2000})

	out, err := report.Encode(row)
	require.NoError(t, err)
	var got internalsv1pb.ActivityReportRow
	require.NoError(t, proto.Unmarshal(out, &got))
	assert.Equal(t, uint32(2), got.GetVersion(), "the version is not lowered")
	assert.Len(t, got.GetReports(), 2)
	assert.Contains(t, string(got.ProtoReflect().GetUnknown()), "from a later version")
}

// Removing a taken report keeps the fields and the version of a row a later
// version wrote, as saving one does.
func TestRemoveKeepsUnknownFields(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	newer := &internalsv1pb.ActivityReportRow{
		Version: 2,
		Reports: []*internalsv1pb.ActivityReport{
			{Response: []byte("taken"), Saved: timestamppb.New(time.UnixMilli(1000))},
			{Response: []byte("other"), Saved: timestamppb.New(time.UnixMilli(2000))},
		},
	}
	b, err := proto.Marshal(newer)
	require.NoError(t, err)
	b = protowire.AppendTag(b, 9, protowire.BytesType)
	b = protowire.AppendBytes(b, []byte("from a later version"))
	st.Put(actorType, "k", "report", b)

	require.NoError(t, s.Remove(t.Context(), "k", report.Report{Response: []byte("taken"), SavedMs: 1000}))
	var got internalsv1pb.ActivityReportRow
	require.NoError(t, proto.Unmarshal(st.Raw(actorType, "k", "report"), &got))
	assert.Equal(t, uint32(2), got.GetVersion(), "the version is not lowered")
	require.Len(t, got.GetReports(), 1)
	assert.Equal(t, []byte("other"), got.GetReports()[0].GetResponse())
	assert.Contains(t, string(got.ProtoReflect().GetUnknown()), "from a later version")
}

// save saves response to key's row as received now.
func save(t *testing.T, s *report.Store, key string, response []byte) error {
	t.Helper()
	_, err := s.SaveReport(t.Context(), key, response, time.Now())
	return err
}

// A refusal of a report with no completion token never replaces another: the
// two can be different dispatches', and each needs its own to fail its wait.
// A refusal with a token still replaces the one before it with that token.
func TestSaveKeepsEveryTokenlessRefusal(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	now := time.Now()
	full := make([]report.Report, 0, 4)
	for i := range 4 {
		full = append(full, report.Report{Response: []byte{byte(i)}, SavedMs: now.UnixMilli()})
	}
	st.Put(actorType, "k", "report", report.Row{Reports: full})

	tokened := func(out string) []byte {
		b, err := proto.Marshal(&protos.ActivityResponse{CompletionToken: "t1", Result: wrapperspb.String(out)})
		require.NoError(t, err)
		return b
	}
	for i, response := range [][]byte{[]byte("first"), []byte("second"), tokened("a"), tokened("b")} {
		_, err := s.SaveReport(t.Context(), "k", response, now.Add(time.Duration(i)*time.Second))
		require.ErrorIs(t, err, report.ErrRefused)
	}
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	tokens := make([]string, 0, len(row.Refusals))
	for _, r := range row.Refusals {
		tokens = append(tokens, r.Token)
	}
	assert.Equal(t, []string{"", "", "t1"}, tokens)
}

// Two daprds writing a key's first row at once, on a store that fails the
// losing first write with a plain error (PostgreSQL, CockroachDB, Oracle):
// the loser reads the row again and adds its report to it.
func TestSaveFirstWriteConflictPlainError(t *testing.T) {
	st := reporttest.New()
	st.PlainFirstWriteConflict = true
	s := report.New(st.Actors(), actorType)
	st.BeforeWrite = func() {
		require.NoError(t, save(t, s, "k", []byte("other daprd's")))
	}
	require.NoError(t, save(t, s, "k", []byte("this daprd's")))

	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	kept := make([]string, 0, len(row.Reports))
	for _, r := range row.Reports {
		kept = append(kept, string(r.Response))
	}
	assert.ElementsMatch(t, []string{"other daprd's", "this daprd's"}, kept)
}

// A refusal records a long completion token as its hash, so that refusals
// stay small whatever tokens a worker sends.
func TestRefusalBoundsLongToken(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	now := time.Now()
	full := make([]report.Report, 0, 4)
	for i := range 4 {
		full = append(full, report.Report{Response: []byte{byte(i)}, SavedMs: now.UnixMilli()})
	}
	st.Put(actorType, "k", "report", report.Row{Reports: full})

	long := strings.Repeat("t", 64*1024)
	b, err := proto.Marshal(&protos.ActivityResponse{CompletionToken: long})
	require.NoError(t, err)
	_, err = s.SaveReport(t.Context(), "k", b, now)
	require.ErrorIs(t, err, report.ErrRefused)
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Refusals, 1)
	assert.Equal(t, report.RefusalToken(long), row.Refusals[0].Token)
	assert.LessOrEqual(t, len(row.Refusals[0].Token), 256)
	assert.Equal(t, "short", report.RefusalToken("short"))
}

// A report with no completion token is recorded as a refusal with no token
// and its receive time, beside the reports the row holds, and is never
// saved: a later dispatch of the key cannot read it.
func TestSaveMiss(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType)
	received := time.UnixMilli(time.Now().UnixMilli())

	require.NoError(t, s.SaveMiss(t.Context(), "k", received))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Empty(t, row.Reports)
	require.Len(t, row.Refusals, 1)
	assert.True(t, received.Equal(row.Refusals[0].At))
	assert.Empty(t, row.Refusals[0].Token)

	require.NoError(t, save(t, s, "k", []byte("tokened")))
	require.NoError(t, s.SaveMiss(t.Context(), "k", received.Add(time.Second)))
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 1)
	assert.Equal(t, []byte("tokened"), row.Reports[0].Response)
	require.Len(t, row.Refusals, 2)
	assert.True(t, received.Add(time.Second).Equal(row.Refusals[1].At))
}

// Two daprds recording a miss of a key at once: both stay.
func TestSaveMissConcurrent(t *testing.T) {
	st := reporttest.New()
	st.PlainFirstWriteConflict = true
	s := report.New(st.Actors(), actorType)
	now := time.UnixMilli(time.Now().UnixMilli())
	st.BeforeWrite = func() {
		require.NoError(t, s.SaveMiss(t.Context(), "k", now))
	}
	require.NoError(t, s.SaveMiss(t.Context(), "k", now.Add(time.Second)))

	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Refusals, 2)
}
