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

package state

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/actors/api"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/state/errors"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

func TestRetention(t *testing.T) {
	t.Parallel()

	completedAt := time.Date(2026, 12, 15, 10, 0, 0, 123456789, time.UTC)
	deadline := completedAt.Add(time.Hour)

	started := func(executionID string) *backend.HistoryEvent {
		return &backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.New(completedAt.Add(-time.Minute)), EventType: &protos.HistoryEvent_ExecutionStarted{
			ExecutionStarted: &protos.ExecutionStartedEvent{Name: "wf", WorkflowInstance: &protos.WorkflowInstance{InstanceId: "actor1", ExecutionId: wrapperspb.String(executionID)}},
		}}
	}
	completed := func(at time.Time) *backend.HistoryEvent {
		return &backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.New(at), EventType: &protos.HistoryEvent_ExecutionCompleted{
			ExecutionCompleted: &protos.ExecutionCompletedEvent{WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED},
		}}
	}
	run := func(executionID string, at time.Time) *State {
		s := NewState(testOpts())
		s.AddToHistory(started(executionID))
		s.AddToHistory(completed(at))
		return s
	}
	ops := func(t *testing.T, s *State) (upserts map[string][]byte, deletes map[string]bool) {
		t.Helper()
		req, err := s.GetSaveRequest("actor1")
		require.NoError(t, err)
		upserts, deletes = map[string][]byte{}, map[string]bool{}
		for _, op := range req.Operations {
			switch r := op.Request.(type) {
			case api.TransactionalUpsert:
				b, _ := r.Value.([]byte)
				upserts[r.Key] = b
			case api.TransactionalDelete:
				deletes[r.Key] = true
			}
		}
		return upserts, deletes
	}
	// load reads back the rows a save of s writes, with the retention row
	// replaced by row when it is set.
	load := func(t *testing.T, s *State, row []byte) *State {
		t.Helper()
		rows, _ := ops(t, s)
		if row != nil {
			rows[retentionKey] = row
		}
		etag := "e"
		st := statefake.New().
			WithGetFn(func(_ context.Context, req *api.GetStateRequest, _ bool) (*api.StateResponse, error) {
				return &api.StateResponse{Data: rows[req.Key], ETag: &etag}, nil
			}).
			WithGetBulkFn(func(_ context.Context, req *api.GetBulkStateRequest, _ bool) (api.BulkStateResponse, error) {
				res := make(api.BulkStateResponse, len(req.Keys))
				for _, k := range req.Keys {
					if data, ok := rows[k]; ok {
						res[k] = api.BulkStateEntry{Data: data, ETag: &etag}
					} else {
						res[k] = api.BulkStateEntry{}
					}
				}
				return res, nil
			})
		loaded, err := loadWorkflowStateOnce(t.Context(), st, "actor1", testOpts())
		require.NoError(t, err)
		require.NotNil(t, loaded)
		return loaded
	}
	purgesRow := func(t *testing.T, s *State) bool {
		t.Helper()
		req, err := s.GetPurgeRequest("actor1")
		require.NoError(t, err)
		for _, op := range req.Operations {
			if d, ok := op.Request.(api.TransactionalDelete); ok && d.Key == retentionKey {
				return true
			}
		}
		return false
	}

	t.Run("a deadline is written stamped with its run and read back", func(t *testing.T) {
		t.Parallel()
		s := run("e1", completedAt)
		s.SetRetention(&deadline)
		upserts, _ := ops(t, s)
		var row retentionRow
		require.NoError(t, json.Unmarshal(upserts[retentionKey], &row))
		assert.Equal(t, "e1", row.ExecutionID)
		assert.True(t, completedAt.Equal(row.CompletedAt))
		require.NotNil(t, row.Deadline)
		assert.True(t, deadline.Equal(*row.Deadline))
		assert.False(t, row.Keep)

		got, ok := load(t, s, nil).RetentionDeadline()
		require.True(t, ok)
		require.NotNil(t, got)
		assert.True(t, deadline.Equal(*got), "the deadline round-trips at nanosecond precision")
	})

	t.Run("keep is written and read back", func(t *testing.T) {
		t.Parallel()
		s := run("e1", completedAt)
		s.SetRetention(nil)
		upserts, _ := ops(t, s)
		assert.JSONEq(t, `{"executionId":"e1","completedAt":"2026-12-15T10:00:00.123456789Z","keep":true}`, string(upserts[retentionKey]))

		got, ok := load(t, s, nil).RetentionDeadline()
		require.True(t, ok)
		assert.Nil(t, got)
	})

	t.Run("no row, as written by an older binary, records no decision", func(t *testing.T) {
		t.Parallel()
		loaded := load(t, run("e1", completedAt), nil)
		_, ok := loaded.RetentionDeadline()
		assert.False(t, ok)
		assert.False(t, purgesRow(t, loaded))
	})

	t.Run("a row from another run is not applied, and is purged", func(t *testing.T) {
		t.Parallel()
		for name, other := range map[string]*State{
			"another execution":  run("e0", completedAt),
			"another completion": run("e1", completedAt.Add(-time.Hour)),
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				other.SetRetention(&deadline)
				stale, _ := ops(t, other)
				loaded := load(t, run("e1", completedAt), stale[retentionKey])
				_, ok := loaded.RetentionDeadline()
				assert.False(t, ok)
				assert.True(t, purgesRow(t, loaded))
			})
		}
	})

	t.Run("an unreadable row is ignored without failing the load, and is purged", func(t *testing.T) {
		t.Parallel()
		for name, row := range map[string]string{
			"not json":             `{`,
			"deadline and keep":    `{"executionId":"e1","completedAt":"2026-12-15T10:00:00.123456789Z","deadline":"2026-12-15T11:00:00Z","keep":true}`,
			"neither":              `{"executionId":"e1","completedAt":"2026-12-15T10:00:00.123456789Z"}`,
			"no completion time":   `{"executionId":"e1","keep":true}`,
			"a later binary's row": `{"v":2}`,
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				loaded := load(t, run("e1", completedAt), []byte(row))
				_, ok := loaded.RetentionDeadline()
				assert.False(t, ok)
				assert.True(t, purgesRow(t, loaded))
			})
		}
	})

	t.Run("Reset drops the decision and the next save deletes the row", func(t *testing.T) {
		t.Parallel()
		s := run("e1", completedAt)
		s.SetRetention(&deadline)
		s.ResetChangeTracking()
		assert.True(t, purgesRow(t, s))

		s.Reset()
		_, ok := s.RetentionDeadline()
		assert.False(t, ok)
		upserts, deletes := ops(t, s)
		assert.NotContains(t, upserts, retentionKey)
		assert.True(t, deletes[retentionKey])
		s.ResetChangeTracking()
		assert.False(t, purgesRow(t, s))
	})

	t.Run("Reset of a state whose row was ignored still deletes it", func(t *testing.T) {
		t.Parallel()
		loaded := load(t, run("e1", completedAt), []byte(`{`))
		loaded.Reset()
		_, deletes := ops(t, loaded)
		assert.True(t, deletes[retentionKey])
	})

	t.Run("a partly loaded state still purges the row", func(t *testing.T) {
		t.Parallel()
		s := run("e1", completedAt)
		s.SetRetention(&deadline)
		rows, _ := ops(t, s)
		// The metadata declares a signature row the store does not hold: the
		// load stops early with a verification error, as for tampered state,
		// and force purge goes on with what it loaded.
		var meta backend.BackendWorkflowStateMetadata
		require.NoError(t, proto.Unmarshal(rows[MetadataKey], &meta))
		meta.SignatureLength = 1
		metaRow, err := proto.Marshal(&meta)
		require.NoError(t, err)
		rows[MetadataKey] = metaRow
		etag := "e"
		st := statefake.New().
			WithGetFn(func(_ context.Context, req *api.GetStateRequest, _ bool) (*api.StateResponse, error) {
				return &api.StateResponse{Data: rows[req.Key], ETag: &etag}, nil
			}).
			WithGetBulkFn(func(_ context.Context, req *api.GetBulkStateRequest, _ bool) (api.BulkStateResponse, error) {
				res := make(api.BulkStateResponse, len(req.Keys))
				for _, k := range req.Keys {
					if data, ok := rows[k]; ok {
						res[k] = api.BulkStateEntry{Data: data, ETag: &etag}
					} else {
						res[k] = api.BulkStateEntry{}
					}
				}
				return res, nil
			})
		opts := testOpts()
		opts.AllowMissingEntries = true
		loaded, err := loadWorkflowStateOnce(t.Context(), st, "actor1", opts)
		var verr *wferrors.VerificationError
		require.ErrorAs(t, err, &verr)
		require.NotNil(t, loaded)
		assert.True(t, purgesRow(t, loaded))
	})

	t.Run("the tamper marker's save carries the decision", func(t *testing.T) {
		t.Parallel()
		prior := NewState(testOpts())
		prior.AddToHistory(started("e1"))
		prior.ResetChangeTracking()
		var saved *api.TransactionalRequest
		st := statefake.New().WithTransactionalStateOperationFn(func(_ context.Context, _ bool, req *api.TransactionalRequest, _ bool) error {
			saved = req
			return nil
		})
		failed, err := MarkAsTamperFailed(t.Context(), st, "actor1", testOpts(), prior, assert.AnError, func(s *State) {
			assert.True(t, s.CommitsCompletion())
			s.SetRetention(&deadline)
		})
		require.NoError(t, err)
		require.NotNil(t, saved)
		var row retentionRow
		for _, op := range saved.Operations {
			if u, ok := op.Request.(api.TransactionalUpsert); ok && u.Key == retentionKey {
				b, _ := u.Value.([]byte)
				require.NoError(t, json.Unmarshal(b, &row))
			}
		}
		assert.Equal(t, "e1", row.ExecutionID)
		assert.True(t, failed.History[len(failed.History)-1].GetTimestamp().AsTime().Equal(row.CompletedAt), "stamped with the marker")
		got, ok := failed.RetentionDeadline()
		require.True(t, ok)
		assert.True(t, deadline.Equal(*got))
	})

	t.Run("only the save that writes the completion commits it", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(started("e1"))
		assert.False(t, s.CommitsCompletion(), "a running instance")
		s.SetRetention(&deadline)
		upserts, _ := ops(t, s)
		assert.NotContains(t, upserts, retentionKey, "no decision before the run completes")
		s.ResetChangeTracking()

		s.AddToHistory(completed(completedAt))
		assert.True(t, s.CommitsCompletion())
		s.ResetChangeTracking()
		assert.False(t, s.CommitsCompletion(), "a later save of a terminal instance")
		s.SetParentNotifyPending(false)
		upserts, _ = ops(t, s)
		assert.NotContains(t, upserts, retentionKey)
	})
}
