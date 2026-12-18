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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report/reporttest"
)

const actorType = "dapr.internal.default.app.activity"

func TestSaveLoadDelete(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType, 0)

	row, _, err := s.Load(t.Context(), "wf::1::0")
	require.NoError(t, err)
	assert.Nil(t, row)

	require.NoError(t, s.Save(t.Context(), "wf::1::0", []byte("result")))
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

// A row keeps the newest reports, oldest first, so neither a newer genuine
// result nor an older one is lost to a single other report.
func TestSaveKeepsLastReports(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType, 0)

	st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{{Response: []byte("older"), SavedMs: time.Now().Add(-time.Hour).UnixMilli()}}})
	require.NoError(t, s.Save(t.Context(), "k", []byte("newer")))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, []byte("older"), row.Reports[0].Response)
	assert.Equal(t, []byte("newer"), row.Reports[1].Response)

	for _, r := range []string{"a", "b", "c", "d"} {
		require.NoError(t, s.Save(t.Context(), "k", []byte(r)))
	}
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 4)
	assert.Equal(t, []byte("d"), row.Reports[3].Response)
	assert.NotEqual(t, []byte("older"), row.Reports[0].Response)
}

// A delete with the ETag of an earlier read keeps a row written after it.
func TestDeleteKeepsNewerRow(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType, 0)

	require.NoError(t, s.Save(t.Context(), "k", []byte("first")))
	_, etag, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{{Response: []byte("second"), SavedMs: time.Now().UnixMilli()}}})

	require.Error(t, s.Delete(t.Context(), "k", etag))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Equal(t, []byte("second"), row.Reports[0].Response)
}

func TestSaveTTL(t *testing.T) {
	st := reporttest.New()
	require.NoError(t, report.New(st.Actors(), actorType, 0).Save(t.Context(), "a", []byte("x")))
	require.NoError(t, report.New(st.Actors(), actorType, 24*time.Hour).Save(t.Context(), "b", []byte("x")))
	require.Len(t, st.Metas, 2)
	assert.Empty(t, st.Metas[0])
	assert.Equal(t, map[string]string{"ttlInSeconds": "86400"}, st.Metas[1])
	assert.False(t, report.New(st.Actors(), actorType, 0).Expires())
	assert.True(t, report.New(st.Actors(), actorType, time.Hour).Expires())
}

// An undecodable row reads as none, and a save replaces it.
func TestUndecodableRow(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType, 0)
	st.Put(actorType, "k", "report", "not a row")

	row, etag, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Nil(t, row)
	assert.NotNil(t, etag)

	require.NoError(t, s.Save(t.Context(), "k", []byte("x")))
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Equal(t, []byte("x"), row.Reports[0].Response)
}

func TestSaveError(t *testing.T) {
	st := reporttest.New()
	st.Fail = errors.New("store down")
	require.ErrorContains(t, report.New(st.Actors(), actorType, 0).Save(t.Context(), "k", []byte("x")), "store down")
}

// Past the newest report, which is always kept, a row keeps older ones only
// while they fit in its size bound.
func TestSaveBoundsRowSize(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType, 0)
	big := make([]byte, 300*1024)

	require.NoError(t, s.Save(t.Context(), "k", big))
	require.NoError(t, s.Save(t.Context(), "k", big))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Len(t, row.Reports, 1, "two large results do not fit one row")

	require.NoError(t, s.Save(t.Context(), "k", []byte("small")))
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, []byte("small"), row.Reports[1].Response)

	huge := make([]byte, 2*1024*1024)
	require.NoError(t, s.Save(t.Context(), "k", huge))
	row, _, err = s.Load(t.Context(), "k")
	require.NoError(t, err)
	assert.Len(t, row.Reports, 1, "the newest is kept whatever its size")
}

// Two daprds writing a key's first row at once, as the former and the new
// owner can during a move, both keep their report: the first write is
// insert-only, and the loser reads the row and adds to it.
func TestSaveConcurrentFirstWrite(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType, 0)
	st.BeforeWrite = func() {
		st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{{Response: []byte("other owner"), SavedMs: time.Now().UnixMilli()}}})
	}

	require.NoError(t, s.Save(t.Context(), "k", []byte("mine")))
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
	s := report.New(st.Actors(), actorType, 0)
	require.NoError(t, s.Save(t.Context(), "k", []byte("other")))
	for range 6 {
		require.NoError(t, s.Save(t.Context(), "k", []byte("again")))
	}
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, []byte("other"), row.Reports[0].Response)
}

// Remove takes out only the given report, deletes the row once it is empty,
// and keeps a report written in between.
func TestRemove(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType, 0)
	require.NoError(t, s.Save(t.Context(), "k", []byte("a")))
	require.NoError(t, s.Save(t.Context(), "k", []byte("b")))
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
	assert.Nil(t, st.Raw(actorType, "k", "report"))
	require.NoError(t, s.Remove(t.Context(), "k", a), "removing from no row is not an error")
}

// A report saved after one stamped by a daprd whose clock runs ahead is still
// the newest in the row, so the trim never drops the report being saved.
func TestSaveKeepsSavedReportAheadClock(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType, 0)
	ahead := time.Now().Add(time.Minute).UnixMilli()
	st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{
		{Response: make([]byte, 600*1024), SavedMs: ahead},
	}})

	require.NoError(t, s.Save(t.Context(), "k", []byte("genuine")))
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.NotEmpty(t, row.Reports)
	last := row.Reports[len(row.Reports)-1]
	assert.Equal(t, []byte("genuine"), last.Response)
	assert.Greater(t, last.SavedMs, ahead)
}

// A report saved again is saved anew, as the newest: a later dispatch of a
// deterministic activity whose worker sends no token reports the same bytes,
// and its dispatcher reads only reports saved since its dispatch.
func TestSaveRepeatSavedAnew(t *testing.T) {
	st := reporttest.New()
	s := report.New(st.Actors(), actorType, 0)
	old := time.Now().Add(-time.Hour).UnixMilli()
	st.Put(actorType, "k", "report", report.Row{Reports: []report.Report{
		{Response: []byte("same"), SavedMs: old},
		{Response: []byte("other"), SavedMs: old + 1},
	}})

	r, err := s.SaveReport(t.Context(), "k", []byte("same"))
	require.NoError(t, err)
	assert.Greater(t, r.SavedMs, old+1)
	row, _, err := s.Load(t.Context(), "k")
	require.NoError(t, err)
	require.Len(t, row.Reports, 2)
	assert.Equal(t, []byte("other"), row.Reports[0].Response)
	assert.Equal(t, r, row.Reports[1])
}
