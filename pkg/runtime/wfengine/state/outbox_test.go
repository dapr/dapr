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
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/actors/api"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/state/errors"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

// memStore is a state store that keeps rows in a map, so a save request can
// be loaded back.
func memStore(rows map[string][]byte) *statefake.Fake {
	return statefake.New().
		WithGetFn(func(_ context.Context, req *api.GetStateRequest, _ bool) (*api.StateResponse, error) {
			return &api.StateResponse{Data: rows[req.Key]}, nil
		}).
		WithGetBulkFn(func(_ context.Context, req *api.GetBulkStateRequest, _ bool) (api.BulkStateResponse, error) {
			res := api.BulkStateResponse{}
			for _, k := range req.Keys {
				if v, ok := rows[k]; ok {
					res[k] = api.BulkStateEntry{Data: v}
				}
			}
			return res, nil
		}).
		WithTransactionalStateOperationFn(func(_ context.Context, _ bool, req *api.TransactionalRequest, _ bool) error {
			for _, op := range req.Operations {
				switch r := op.Request.(type) {
				case api.TransactionalUpsert:
					rows[r.Key] = r.Value.([]byte)
				case api.TransactionalDelete:
					delete(rows, r.Key)
				}
			}
			return nil
		})
}

func save(t *testing.T, rows map[string][]byte, s *State) {
	t.Helper()
	req, err := s.GetSaveRequest("wf-1")
	require.NoError(t, err)
	require.NoError(t, memStore(rows).TransactionalStateOperation(t.Context(), false, req, false))
	s.ResetChangeTracking()
}

func load(t *testing.T, rows map[string][]byte) *State {
	t.Helper()
	s, err := LoadWorkflowState(t.Context(), memStore(rows), "wf-1", testOpts())
	require.NoError(t, err)
	require.NotNil(t, s)
	return s
}

func sentEvent(id int32, target string) *backend.HistoryEvent {
	return &backend.HistoryEvent{
		EventId:   id,
		Timestamp: timestamppb.New(time.Date(2026, 12, 10, 12, 0, int(id), 0, time.UTC)),
		EventType: &protos.HistoryEvent_EventSent{
			EventSent: &protos.EventSentEvent{InstanceId: target, Name: "ping"},
		},
	}
}

func TestOutbox(t *testing.T) {
	t.Parallel()

	turn := func(continued bool, events ...*backend.HistoryEvent) *backend.WorkflowRuntimeState {
		return &backend.WorkflowRuntimeState{NewEvents: events, ContinuedAsNew: continued}
	}

	t.Run("a sent event is saved with its turn and loaded back", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		s.ApplyRuntimeStateChanges(turn(false, startedEvent(0, "exec-1"), sentEvent(1, "b")))
		save(t, rows, s)
		require.Contains(t, rows, outboxKey)

		got := load(t, rows)
		require.Len(t, got.Outbox(), 1)
		assert.Equal(t, "b", got.Outbox()[0].GetEventSent().GetInstanceId())
	})

	t.Run("acknowledged events leave the outbox and the last one deletes the row", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		s.ApplyRuntimeStateChanges(turn(false, testEvent(0), sentEvent(1, "b"), sentEvent(2, "c")))
		save(t, rows, s)

		got := load(t, rows)
		got.RemoveFromOutbox([]*backend.HistoryEvent{sentEvent(1, "b")})
		save(t, rows, got)
		got = load(t, rows)
		require.Len(t, got.Outbox(), 1)
		assert.Equal(t, "c", got.Outbox()[0].GetEventSent().GetInstanceId())

		got.RemoveFromOutbox([]*backend.HistoryEvent{sentEvent(2, "c")})
		save(t, rows, got)
		assert.NotContains(t, rows, outboxKey)
		assert.False(t, load(t, rows).HasOutbox())
	})

	t.Run("a tombstone empties the outbox it holds and keeps the row for the purge", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		s.ApplyRuntimeStateChanges(turn(false, startedEvent(0, "exec-1"), sentEvent(1, "b")))
		save(t, rows, s)

		got, err := MarkAsTamperFailed(t.Context(), memStore(rows), "wf-1", testOpts(), load(t, rows), errors.New("inbox tampered"))
		require.NoError(t, err)
		assert.False(t, got.HasOutbox())
		require.Contains(t, rows, outboxKey)

		req, err := got.GetPurgeRequest("wf-1")
		require.NoError(t, err)
		assert.True(t, slices.ContainsFunc(req.Operations, func(op api.TransactionalOperation) bool {
			d, ok := op.Request.(api.TransactionalDelete)
			return ok && d.Key == outboxKey
		}))
	})

	t.Run("reset drops the outbox", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		s.ApplyRuntimeStateChanges(turn(false, testEvent(0), sentEvent(1, "b")))
		save(t, rows, s)

		got := load(t, rows)
		got.Reset()
		got.AddToHistory(testEvent(0))
		save(t, rows, got)
		assert.NotContains(t, rows, outboxKey)
	})

	t.Run("purge deletes a stored outbox", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		s.ApplyRuntimeStateChanges(turn(false, testEvent(0), sentEvent(1, "b")))
		save(t, rows, s)

		req, err := load(t, rows).GetPurgeRequest("wf-1")
		require.NoError(t, err)
		require.NoError(t, memStore(rows).TransactionalStateOperation(t.Context(), false, req, false))
		assert.NotContains(t, rows, outboxKey)
	})

	t.Run("sends with the same clock reading get distinct timestamps", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		a, b := sentEvent(1, "b"), sentEvent(2, "b")
		b.Timestamp = a.GetTimestamp()
		s.ApplyRuntimeStateChanges(turn(false, testEvent(0), a, b))
		save(t, rows, s)

		got := load(t, rows)
		require.Len(t, got.Outbox(), 2)
		first, second := got.Outbox()[0].GetTimestamp().AsTime(), got.Outbox()[1].GetTimestamp().AsTime()
		assert.True(t, second.After(first))
		// History carries the same timestamps the target receives.
		assert.Equal(t, second, got.History[2].GetTimestamp().AsTime())
	})

	t.Run("a send gets a timestamp after an earlier send already delivered", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		a := sentEvent(1, "b")
		s.ApplyRuntimeStateChanges(turn(false, testEvent(0), a))
		save(t, rows, s)

		got := load(t, rows)
		got.RemoveFromOutbox([]*backend.HistoryEvent{a})
		b := sentEvent(2, "b")
		b.Timestamp = a.GetTimestamp()
		got.ApplyRuntimeStateChanges(turn(false, b))
		save(t, rows, got)

		got = load(t, rows)
		require.Len(t, got.Outbox(), 1)
		assert.True(t, got.Outbox()[0].GetTimestamp().AsTime().After(a.GetTimestamp().AsTime()))
	})

	t.Run("a row stores its execution and history positions", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		s.ApplyRuntimeStateChanges(turn(false, startedEvent(0, "exec-1"), sentEvent(1, "b"), testEvent(2), sentEvent(3, "c")))
		save(t, rows, s)
		assert.JSONEq(t, `{"executionId":"exec-1","positions":[1,3]}`, string(rows[outboxKey]))
	})

	// A daprd without the outbox does not delete the row when it continues
	// the workflow as new, so the next execution finds a row whose positions
	// point into a history it did not write.
	t.Run("a row of another execution is ignored and a purge deletes it", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		s.ApplyRuntimeStateChanges(turn(false, startedEvent(0, "exec-2"), testEvent(1)))
		save(t, rows, s)
		rows[outboxKey] = []byte(`{"executionId":"exec-1","positions":[1,5]}`)

		got := load(t, rows)
		assert.False(t, got.HasOutbox())
		req, err := got.GetPurgeRequest("wf-1")
		require.NoError(t, err)
		assert.Contains(t, req.Operations, api.TransactionalOperation{
			Operation: api.Delete,
			Request:   api.TransactionalDelete{Key: outboxKey},
		})
	})

	for name, row := range map[string]string{
		"a position that is not a sent event": `{"positions":[0]}`,
		"a negative position":                 `{"positions":[-1]}`,
		"a repeated position":                 `{"positions":[1,1]}`,
		"a row that is not an object":         `[1]`,
	} {
		t.Run("load rejects "+name, func(t *testing.T) {
			t.Parallel()
			rows := map[string][]byte{}
			s := NewState(testOpts())
			s.ApplyRuntimeStateChanges(turn(false, testEvent(0), sentEvent(1, "b")))
			save(t, rows, s)
			rows[outboxKey] = []byte(row)

			_, err := LoadWorkflowState(t.Context(), memStore(rows), "wf-1", testOpts())
			var verr *wferrors.VerificationError
			require.ErrorAs(t, err, &verr)
		})
	}

	// A load that reads the metadata before a save and the outbox row after
	// it sees a position past the history it loaded. That is a race, not
	// tampering: the load is retried and, if the row still points past the
	// history, fails without a VerificationError.
	t.Run("a position past the history is retried and is not tampering", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		s.ApplyRuntimeStateChanges(turn(false, testEvent(0), sentEvent(1, "b")))
		save(t, rows, s)
		rows[outboxKey] = []byte(`{"positions":[5]}`)

		var bulkGets int
		store := memStore(rows)
		bulk := store.WithGetBulkFn(func(_ context.Context, req *api.GetBulkStateRequest, _ bool) (api.BulkStateResponse, error) {
			bulkGets++
			res := api.BulkStateResponse{}
			for _, k := range req.Keys {
				if v, ok := rows[k]; ok {
					res[k] = api.BulkStateEntry{Data: v}
				}
			}
			return res, nil
		})
		_, err := LoadWorkflowState(t.Context(), bulk, "wf-1", testOpts())
		require.Error(t, err)
		var verr *wferrors.VerificationError
		assert.NotErrorAs(t, err, &verr)
		assert.Greater(t, bulkGets, 1)
	})

	// A force purge loads with missing history rows allowed, so the outbox
	// may point past what it loaded. The purge only deletes the row.
	t.Run("a force purge load does not parse the outbox", func(t *testing.T) {
		t.Parallel()
		rows := map[string][]byte{}
		s := NewState(testOpts())
		s.ApplyRuntimeStateChanges(turn(false, testEvent(0), sentEvent(1, "b")))
		save(t, rows, s)
		rows[outboxKey] = []byte(`{"positions":[5]}`)

		opts := testOpts()
		opts.AllowMissingEntries = true
		s, err := LoadWorkflowState(t.Context(), memStore(rows), "wf-1", opts)
		require.NoError(t, err)
		assert.False(t, s.HasOutbox())
		req, err := s.GetPurgeRequest("wf-1")
		require.NoError(t, err)
		assert.Contains(t, req.Operations, api.TransactionalOperation{
			Operation: api.Delete,
			Request:   api.TransactionalDelete{Key: outboxKey},
		})
	})
}

func startedEvent(id int32, executionID string) *backend.HistoryEvent {
	return &backend.HistoryEvent{
		EventId:   id,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionStarted{
			ExecutionStarted: &protos.ExecutionStartedEvent{
				WorkflowInstance: &protos.WorkflowInstance{InstanceId: "wf-1", ExecutionId: wrapperspb.String(executionID)},
			},
		},
	}
}
