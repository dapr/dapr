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
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	contribstate "github.com/dapr/components-contrib/state"
	"github.com/dapr/dapr/pkg/actors"
	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/state"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.actors.targets.workflow.report")

// stateKey keys the row under the activity actor's state.
const stateKey = "report"

// opTimeout bounds each state operation.
const opTimeout = 10 * time.Second

// Row holds the last reports saved for one activity key, oldest first.
type Row struct {
	Reports []Report `json:"r"`
}

// Report is one saved report: the ActivityResponse as the worker sent it,
// and when it was saved.
type Report struct {
	Response []byte `json:"r"`
	SavedMs  int64  `json:"t"`
}

// SavedAt is when the report was saved, on the clock of the daprd that saved
// it.
func (r *Report) SavedAt() time.Time {
	return time.UnixMilli(r.SavedMs)
}

// rowReports bounds the reports a row keeps. A key gets more than one report
// when a result is reported again, or when a superseded dispatch reports
// late: keeping a few, not only the newest, lets the dispatcher find its own
// result among them, as the engine discards the others by their token.
const rowReports = 4

// rowBytes bounds the size of the results a row keeps beyond its newest one,
// which it always keeps: stores limit the size of an item, and a row of four
// large results could exceed it where one does not.
const rowBytes = 512 * 1024

type Store struct {
	actors    actors.Interface
	actorType string
	ttl       time.Duration
}

// New returns the store of report rows of the activity actor type. With ttl
// set, rows expire after it; actor state supports a TTL only under the
// ActorStateTTL feature.
func New(a actors.Interface, activityActorType string, ttl time.Duration) *Store {
	return &Store{actors: a, actorType: activityActorType, ttl: ttl}
}

// Expires reports whether rows expire on their own.
func (s *Store) Expires() bool {
	return s.ttl > 0
}

func (s *Store) state(ctx context.Context) (state.Interface, error) {
	return s.actors.State(ctx)
}

// writeAttempts bounds the read-then-write rounds of Save that a concurrent
// write of the same row can cost.
const writeAttempts = 3

// Save adds response to the row of the activity actor actorID. The row keeps
// the rowReports newest reports, so a newer genuine result is never dropped
// for an older one, nor an older genuine result for a late stale one; the
// report saved is the newest in the row it writes, even when another daprd's
// clock runs ahead, so it is never the one trimmed. The write is conditional
// on the row the read found (every state store that can hold actor state
// honours the first-write option in a transaction), so two daprds writing at
// once, as the key's former and new owner can during a move, cannot
// overwrite each other's reports.
func (s *Store) Save(ctx context.Context, actorID string, response []byte) error {
	_, err := s.SaveReport(ctx, actorID, response)
	return err
}

// SaveReport is Save, and returns the report as the row holds it.
func (s *Store) SaveReport(ctx context.Context, actorID string, response []byte) (Report, error) {
	var err error
	for range writeAttempts {
		var cur *Row
		var etag *string
		cur, etag, err = s.Load(ctx, actorID)
		if err != nil {
			return Report{}, err
		}
		row := Row{}
		if cur != nil {
			row.Reports = cur.Reports
		}
		// The same report again, as a retried call or a later dispatch of a
		// deterministic tokenless activity sends it, is kept once, so that
		// repeats cannot push other reports out of the row, and saved anew:
		// a dispatcher reads only reports saved since its dispatch.
		row.Reports = slices.DeleteFunc(row.Reports, func(r Report) bool { return bytes.Equal(r.Response, response) })
		slices.SortStableFunc(row.Reports, func(a, b Report) int { return cmp.Compare(a.SavedMs, b.SavedMs) })
		report := Report{Response: response, SavedMs: time.Now().UnixMilli()}
		if n := len(row.Reports); n > 0 && row.Reports[n-1].SavedMs >= report.SavedMs {
			report.SavedMs = row.Reports[n-1].SavedMs + 1
		}
		row.Reports = trimReports(append(row.Reports, report))
		err = s.upsert(ctx, actorID, row, etag)
		if err == nil {
			return report, nil
		}
		var etagErr *contribstate.ETagError
		if !errors.As(err, &etagErr) || etagErr.Kind() != contribstate.ETagMismatch {
			return Report{}, err
		}
	}
	return Report{}, err
}

func (s *Store) upsert(ctx context.Context, actorID string, row Row, etag *string) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	var md map[string]string
	if s.ttl > 0 {
		md = map[string]string{"ttlInSeconds": strconv.Itoa(int(s.ttl.Seconds()))}
	}
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	return st.TransactionalStateOperation(ctx, true, &actorsapi.TransactionalRequest{
		ActorType: s.actorType,
		ActorID:   actorID,
		Operations: []actorsapi.TransactionalOperation{{
			Operation: actorsapi.Upsert,
			Request: actorsapi.TransactionalUpsert{
				Key:      stateKey,
				Value:    row,
				ETag:     etag,
				Metadata: md,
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
	var row Row
	if err := json.Unmarshal(res.Data, &row); err != nil {
		log.Warnf("Ignoring an undecodable report row of activity actor '%s': %v", actorID, err)
		return nil, res.ETag, nil
	}
	return &row, res.ETag, nil
}

// Remove takes report out of the row of the activity actor actorID, once the
// dispatch it was delivered to took it, and deletes the row when it held
// nothing else. The other reports stay: they can be another dispatch's. A
// report written meanwhile is kept, as the write is conditional on the row
// the read found.
func (s *Store) Remove(ctx context.Context, actorID string, report Report) error {
	var err error
	for range writeAttempts {
		var cur *Row
		var etag *string
		cur, etag, err = s.Load(ctx, actorID)
		if err != nil || cur == nil {
			return err
		}
		kept := slices.DeleteFunc(slices.Clone(cur.Reports), func(r Report) bool {
			return r.SavedMs == report.SavedMs && bytes.Equal(r.Response, report.Response)
		})
		switch {
		case len(kept) == len(cur.Reports):
			return nil
		case len(kept) == 0:
			err = s.Delete(ctx, actorID, etag)
		default:
			err = s.upsert(ctx, actorID, Row{Reports: kept}, etag)
		}
		var etagErr *contribstate.ETagError
		if !errors.As(err, &etagErr) || etagErr.Kind() != contribstate.ETagMismatch {
			return err
		}
	}
	return err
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

// trimReports keeps the newest reports, at most rowReports of them and, past
// the newest, within rowBytes. reports are oldest first.
func trimReports(reports []Report) []Report {
	if n := len(reports); n > rowReports {
		reports = reports[n-rowReports:]
	}
	size := len(reports[len(reports)-1].Response)
	keep := len(reports) - 1
	for keep > 0 && size+len(reports[keep-1].Response) <= rowBytes {
		keep--
		size += len(reports[keep].Response)
	}
	return reports[keep:]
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
