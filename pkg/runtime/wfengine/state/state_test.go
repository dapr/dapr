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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"testing"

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
	"github.com/dapr/kit/crypto/spiffe/signer"
	"github.com/dapr/kit/ptr"
)

func sha256Sum(b []byte) []byte {
	d := sha256.Sum256(b)
	return d[:]
}

func addSig(t *testing.T, s *State, sig *backend.HistorySignature) {
	t.Helper()
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(sig)
	require.NoError(t, err)
	s.AddSignature(sig, raw)
}

func testOpts() Options {
	return Options{
		AppID:             "test-app",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
	}
}

func testEvent(id int32) *backend.HistoryEvent {
	return &backend.HistoryEvent{
		EventId:   id,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_WorkflowStarted{
			WorkflowStarted: &protos.WorkflowStartedEvent{},
		},
	}
}

func TestGetMultiEntryKeyName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		prefix string
		index  uint64
		want   string
	}{
		{"history", 0, "history-000000"},
		{"history", 1, "history-000001"},
		{"history", 42, "history-000042"},
		{"history", 999999, "history-999999"},
		{"history", 1000000, "history-1000000"},
		{"inbox", 5, "inbox-000005"},
		{"sigcert", 0, "sigcert-000000"},
		{"signature", 123, "signature-000123"},
	}

	for _, tc := range tests {
		got := getMultiEntryKeyName(tc.prefix, tc.index)
		assert.Equal(t, tc.want, got, "prefix=%s index=%d", tc.prefix, tc.index)
	}
}

func TestNewState(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	assert.Equal(t, uint64(1), s.Generation)
	assert.Empty(t, s.Inbox)
	assert.Empty(t, s.History)
	assert.Empty(t, s.SigningCertificates)
	assert.Empty(t, s.Signatures)
}

func TestAddToHistory(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	e1 := testEvent(0)
	e2 := testEvent(1)
	s.AddToHistory(e1)
	s.AddToHistory(e2)

	assert.Len(t, s.History, 2)
	assert.Equal(t, 2, s.historyAddedCount)
}

func TestAddSigningCertificateAndSignature(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	cert := &backend.SigningCertificate{Certificate: []byte("cert-data")}
	sig := &backend.HistorySignature{
		StartEventIndex: 0,
		EventCount:      1,
		Signature:       []byte("sig-data"),
	}

	s.AddSigningCertificate(cert)
	addSig(t, s, sig)

	assert.Len(t, s.SigningCertificates, 1)
	assert.Equal(t, 1, s.signingCertificatesAddedCount)
	assert.Len(t, s.Signatures, 1)
	assert.Equal(t, 1, s.signaturesAddedCount)
}

func TestReset(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToInbox(testEvent(0))
	s.AddToHistory(testEvent(0))
	s.AddToHistory(testEvent(1))
	s.AddSigningCertificate(&backend.SigningCertificate{Certificate: []byte("cert")})
	addSig(t, s, &backend.HistorySignature{Signature: []byte("sig")})
	s.CustomStatus = wrapperspb.String("running")

	s.Reset()

	assert.Nil(t, s.Inbox)
	assert.Nil(t, s.History)
	assert.Nil(t, s.SigningCertificates)
	assert.Nil(t, s.Signatures)
	assert.Nil(t, s.CustomStatus)
	assert.Equal(t, uint64(2), s.Generation)

	// Removed counts should reflect the items that were cleared.
	assert.Equal(t, 1, s.inboxRemovedCount)
	assert.Equal(t, 2, s.historyRemovedCount)
	assert.Equal(t, 1, s.signingCertificatesRemovedCount)
	assert.Equal(t, 1, s.signaturesRemovedCount)

	// Added counts should be zeroed.
	assert.Equal(t, 0, s.inboxAddedCount)
	assert.Equal(t, 0, s.historyAddedCount)
	assert.Equal(t, 0, s.signingCertificatesAddedCount)
	assert.Equal(t, 0, s.signaturesAddedCount)
}

func TestResetChangeTracking(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToHistory(testEvent(0))
	s.AddSigningCertificate(&backend.SigningCertificate{Certificate: []byte("cert")})
	addSig(t, s, &backend.HistorySignature{Signature: []byte("sig")})
	s.SetMarshaledNewHistory([][]byte{{1, 2, 3}})

	s.ResetChangeTracking()

	assert.Equal(t, 0, s.historyAddedCount)
	assert.Equal(t, 0, s.historyRemovedCount)
	assert.Equal(t, 0, s.signingCertificatesAddedCount)
	assert.Equal(t, 0, s.signingCertificatesRemovedCount)
	assert.Equal(t, 0, s.signaturesAddedCount)
	assert.Equal(t, 0, s.signaturesRemovedCount)
	assert.Nil(t, s.marshaledNewHistory)
}

func TestApplyRuntimeStateChanges(t *testing.T) {
	t.Parallel()

	t.Run("without continue-as-new", func(t *testing.T) {
		t.Parallel()

		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.AddSigningCertificate(&backend.SigningCertificate{Certificate: []byte("cert")})
		addSig(t, s, &backend.HistorySignature{Signature: []byte("sig")})

		// Reset tracking so we can see what ApplyRuntimeStateChanges does.
		s.ResetChangeTracking()

		rs := &backend.WorkflowRuntimeState{
			NewEvents: []*backend.HistoryEvent{testEvent(1), testEvent(2)},
		}

		s.ApplyRuntimeStateChanges(rs)

		// History should grow, signing data stays.
		assert.Len(t, s.History, 3)
		assert.Equal(t, 2, s.historyAddedCount)
		assert.Len(t, s.SigningCertificates, 1)
		assert.Len(t, s.Signatures, 1)
	})

	t.Run("with continue-as-new", func(t *testing.T) {
		t.Parallel()

		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.AddToHistory(testEvent(1))
		s.AddSigningCertificate(&backend.SigningCertificate{Certificate: []byte("cert")})
		addSig(t, s, &backend.HistorySignature{Signature: []byte("sig")})

		// Reset tracking so we can see what ApplyRuntimeStateChanges does.
		s.ResetChangeTracking()

		rs := &backend.WorkflowRuntimeState{
			ContinuedAsNew: true,
			NewEvents:      []*backend.HistoryEvent{testEvent(0)},
		}

		s.ApplyRuntimeStateChanges(rs)

		// Old history and signing data should be cleared.
		assert.Len(t, s.History, 1)
		assert.Equal(t, 1, s.historyAddedCount)
		assert.Equal(t, 2, s.historyRemovedCount)
		assert.Empty(t, s.SigningCertificates)
		assert.Equal(t, 1, s.signingCertificatesRemovedCount)
		assert.Empty(t, s.Signatures)
		assert.Equal(t, 1, s.signaturesRemovedCount)
	})
}

func TestSetMarshaledNewHistory(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())
	raw := [][]byte{{1, 2, 3}, {4, 5, 6}}

	s.SetMarshaledNewHistory(raw)
	assert.Equal(t, raw, s.marshaledNewHistory)
}

func TestGetSaveRequest_HistoryWithMarshaledBytes(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	e := testEvent(0)
	s.AddToHistory(e)

	// Pre-marshal with deterministic marshaling.
	marshaledBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(e)
	require.NoError(t, err)
	s.SetMarshaledNewHistory([][]byte{marshaledBytes})

	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	// Find the history upsert operation.
	var historyOp *api.TransactionalUpsert
	for _, op := range req.Operations {
		if op.Operation == api.Upsert {
			if u, ok := op.Request.(api.TransactionalUpsert); ok {
				if u.Key == "history-000000" {
					historyOp = &u
					break
				}
			}
		}
	}

	require.NotNil(t, historyOp, "expected history-000000 upsert")
	assert.Equal(t, marshaledBytes, historyOp.Value, "persisted bytes should match pre-marshaled bytes")
}

func TestGetSaveRequest_HistoryWithoutMarshaledBytes(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	e := testEvent(0)
	s.AddToHistory(e)

	// No SetMarshaledNewHistory call — should use proto.Marshal fallback.
	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	expected, err := proto.Marshal(e)
	require.NoError(t, err)

	var historyOp *api.TransactionalUpsert
	for _, op := range req.Operations {
		if op.Operation == api.Upsert {
			if u, ok := op.Request.(api.TransactionalUpsert); ok {
				if u.Key == "history-000000" {
					historyOp = &u
					break
				}
			}
		}
	}

	require.NotNil(t, historyOp, "expected history-000000 upsert")
	assert.Equal(t, expected, historyOp.Value)
}

func TestGetSaveRequest_InboxExcludesUnpersistedTimerEvents(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToInbox(testEvent(0))

	// A timer wake appends TimerFired directly to the in-memory inbox
	// without going through AddToInbox (orchestrator run path); it is never
	// persisted as an inbox key. A save taken while it is still in the inbox
	// (workflow stall, abandoned continue-as-new) must not count it.
	s.Inbox = append(s.Inbox, &backend.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_TimerFired{
			TimerFired: &protos.TimerFiredEvent{TimerId: 1},
		},
	})

	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	var inboxKeys []string
	var metadata *backend.BackendWorkflowStateMetadata
	for _, op := range req.Operations {
		if op.Operation != api.Upsert {
			continue
		}
		u, ok := op.Request.(api.TransactionalUpsert)
		if !ok {
			continue
		}
		switch {
		case u.Key == MetadataKey:
			metadata = new(backend.BackendWorkflowStateMetadata)
			require.NoError(t, proto.Unmarshal(u.Value.([]byte), metadata))
		case strings.HasPrefix(u.Key, inboxKeyPrefix):
			inboxKeys = append(inboxKeys, u.Key)
		}
	}

	require.NotNil(t, metadata, "expected a metadata upsert")
	assert.Equal(t, []string{"inbox-000000"}, inboxKeys, "only the non-timer event should be persisted")
	assert.Equal(t, uint64(1), metadata.GetInboxLength(),
		"metadata must declare exactly the inbox keys that exist in the store, or the next load will fail on a phantom key")
}

func TestGetSaveRequest_SigningDataOperations(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToHistory(testEvent(0))
	s.AddSigningCertificate(&backend.SigningCertificate{Certificate: []byte("cert-data")})
	addSig(t, s, &backend.HistorySignature{
		StartEventIndex: 0,
		EventCount:      1,
		Signature:       []byte("sig-data"),
	})

	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	// Collect operation keys by type.
	upsertKeys := make(map[string]bool)
	for _, op := range req.Operations {
		if op.Operation == api.Upsert {
			if u, ok := op.Request.(api.TransactionalUpsert); ok {
				upsertKeys[u.Key] = true
			}
		}
	}

	assert.True(t, upsertKeys["sigcert-000000"], "expected sigcert upsert")
	assert.True(t, upsertKeys["signature-000000"], "expected signature upsert")
	assert.True(t, upsertKeys["metadata"], "expected metadata upsert")
}

func TestGetSaveRequest_DeletesOnReset(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	// Add history and signing data, then reset to simulate continue-as-new.
	s.AddToHistory(testEvent(0))
	s.AddToHistory(testEvent(1))
	s.AddSigningCertificate(&backend.SigningCertificate{Certificate: []byte("cert")})
	addSig(t, s, &backend.HistorySignature{Signature: []byte("sig1")})
	addSig(t, s, &backend.HistorySignature{Signature: []byte("sig2")})

	s.Reset()

	// Add one new history event after reset.
	s.AddToHistory(testEvent(0))

	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	deleteKeys := make(map[string]bool)
	upsertKeys := make(map[string]bool)
	for _, op := range req.Operations {
		switch op.Operation {
		case api.Delete:
			if d, ok := op.Request.(api.TransactionalDelete); ok {
				deleteKeys[d.Key] = true
			}
		case api.Upsert:
			if u, ok := op.Request.(api.TransactionalUpsert); ok {
				upsertKeys[u.Key] = true
			}
		}
	}

	// New event at index 0 should be upserted.
	assert.True(t, upsertKeys["history-000000"], "expected history-000000 upsert")

	// Old event at index 1 should be deleted.
	assert.True(t, deleteKeys["history-000001"], "expected history-000001 delete")

	// Old signing data should be deleted.
	assert.True(t, deleteKeys["sigcert-000000"], "expected sigcert-000000 delete")
	assert.True(t, deleteKeys["signature-000000"], "expected signature-000000 delete")
	assert.True(t, deleteKeys["signature-000001"], "expected signature-000001 delete")
}

func TestGetSaveRequest_PreAllocatesOperations(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	// Add several items so we can verify pre-allocation.
	for i := range 5 {
		s.AddToHistory(testEvent(int32(i)))
	}
	s.AddSigningCertificate(&backend.SigningCertificate{Certificate: []byte("cert")})
	addSig(t, s, &backend.HistorySignature{Signature: []byte("sig")})

	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	// The slice should have been pre-allocated to exactly fit without
	// triggering append growth beyond the initial capacity.
	// We expect: 5 history + 1 sigcert + 1 signature + 1 customStatus + 1 metadata = 9
	assert.Len(t, req.Operations, 9)
}

func TestGetPurgeRequest(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToInbox(testEvent(0))
	s.AddToHistory(testEvent(0))
	s.AddToHistory(testEvent(1))
	s.AddSigningCertificate(&backend.SigningCertificate{Certificate: []byte("cert")})
	addSig(t, s, &backend.HistorySignature{Signature: []byte("sig1")})
	addSig(t, s, &backend.HistorySignature{Signature: []byte("sig2")})
	s.CustomStatus = wrapperspb.String("running")
	s.SetIncomingHistory(&protos.PropagatedHistory{})
	// Simulate a successful save so the persistence flags reflect that the
	// optional keys are present in the store.
	s.ResetChangeTracking()

	req, err := s.GetPurgeRequest("actor1")
	require.NoError(t, err)

	deleteKeys := make(map[string]bool)
	for _, op := range req.Operations {
		if op.Operation == api.Delete {
			if d, ok := op.Request.(api.TransactionalDelete); ok {
				deleteKeys[d.Key] = true
			}
		}
	}

	assert.True(t, deleteKeys["inbox-000000"])
	assert.True(t, deleteKeys["history-000000"])
	assert.True(t, deleteKeys["history-000001"])
	assert.True(t, deleteKeys["sigcert-000000"])
	assert.True(t, deleteKeys["signature-000000"])
	assert.True(t, deleteKeys["signature-000001"])
	assert.True(t, deleteKeys["customStatus"])
	assert.True(t, deleteKeys["metadata"])
	assert.True(t, deleteKeys["propagated-history"])

	// Total: 1 inbox + 2 history + 1 sigcert + 2 sig + customStatus + metadata + propagated-history = 9
	assert.Len(t, req.Operations, 9)
}

func TestGetPurgeRequest_OmitsAbsentOptionalKeys(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToInbox(testEvent(0))
	s.AddToHistory(testEvent(0))

	req, err := s.GetPurgeRequest("actor1")
	require.NoError(t, err)

	deleteKeys := make(map[string]bool)
	for _, op := range req.Operations {
		if op.Operation == api.Delete {
			if d, ok := op.Request.(api.TransactionalDelete); ok {
				deleteKeys[d.Key] = true
			}
		}
	}

	assert.True(t, deleteKeys["inbox-000000"])
	assert.True(t, deleteKeys["history-000000"])
	assert.True(t, deleteKeys["metadata"])
	assert.False(t, deleteKeys["customStatus"], "customStatus delete must be omitted when not persisted")
	assert.False(t, deleteKeys["propagated-history"], "propagated-history delete must be omitted when not persisted")

	// Total: 1 inbox + 1 history + metadata = 3
	assert.Len(t, req.Operations, 3)
}

// TestResetChangeTracking_UpdatesPersistedFlags asserts that the persistence
// flags reflect the keys actually upserted by the save request.
func TestResetChangeTracking_UpdatesPersistedFlags(t *testing.T) {
	t.Parallel()

	t.Run("history change upserts customStatus", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		assert.False(t, s.customStatusPersisted)
		s.ResetChangeTracking()
		assert.True(t, s.customStatusPersisted)
		assert.False(t, s.propagatedHistoryPersisted)
	})

	t.Run("no history change leaves customStatus flag unchanged", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToInbox(testEvent(0))
		s.ResetChangeTracking()
		assert.False(t, s.customStatusPersisted)
	})

	t.Run("setting incoming history marks propagated-history persisted", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.SetIncomingHistory(&protos.PropagatedHistory{})
		s.ResetChangeTracking()
		assert.True(t, s.propagatedHistoryPersisted)
	})

	t.Run("clearing incoming history marks propagated-history not persisted", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.propagatedHistoryPersisted = true
		s.SetIncomingHistory(nil)
		s.ResetChangeTracking()
		assert.False(t, s.propagatedHistoryPersisted)
	})
}

// TestLoadWorkflowState_SetsPersistedFlagsFromETag asserts that the
// load-time observation path captures whether customStatus and
// propagated-history exist in the store independently of any save: their
// persistence flags are derived solely from the bulk-get ETag, which is the
// authoritative signal that lets a freshly loaded State emit the correct
// purge batch even when the keys hold empty data (customStatus is upserted
// with an empty proto whenever history changes, so an absent Data slice is
// not sufficient evidence of absence in the store).
func TestLoadWorkflowState_SetsPersistedFlagsFromETag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                        string
		customStatusETag            *string
		propagatedHistoryETag       *string
		wantCustomStatusPersisted   bool
		wantPropagatedHistPersisted bool
		wantCustomStatusInPurge     bool
		wantPropagatedHistInPurge   bool
	}{
		{
			name:                        "both keys absent",
			customStatusETag:            nil,
			propagatedHistoryETag:       nil,
			wantCustomStatusPersisted:   false,
			wantPropagatedHistPersisted: false,
			wantCustomStatusInPurge:     false,
			wantPropagatedHistInPurge:   false,
		},
		{
			name:                        "customStatus persisted with empty proto",
			customStatusETag:            ptr.Of("etag-cs"),
			propagatedHistoryETag:       nil,
			wantCustomStatusPersisted:   true,
			wantPropagatedHistPersisted: false,
			wantCustomStatusInPurge:     true,
			wantPropagatedHistInPurge:   false,
		},
		{
			name:                        "propagated-history persisted",
			customStatusETag:            nil,
			propagatedHistoryETag:       ptr.Of("etag-ph"),
			wantCustomStatusPersisted:   false,
			wantPropagatedHistPersisted: true,
			wantCustomStatusInPurge:     false,
			wantPropagatedHistInPurge:   true,
		},
		{
			name:                        "both keys persisted",
			customStatusETag:            ptr.Of("etag-cs"),
			propagatedHistoryETag:       ptr.Of("etag-ph"),
			wantCustomStatusPersisted:   true,
			wantPropagatedHistPersisted: true,
			wantCustomStatusInPurge:     true,
			wantPropagatedHistInPurge:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const actorID = "wf-load-flags"

			metaBytes, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{
				HistoryLength: 1,
				Generation:    1,
			})
			require.NoError(t, err)
			histBytes, err := proto.Marshal(testEvent(0))
			require.NoError(t, err)

			// Empty Data is the realistic case for customStatus: when the
			// runtime upserts an empty StringValue the marshalled bytes are
			// zero length, so the ETag is the only signal that the row
			// exists in the store.
			bulk := map[string]api.BulkStateEntry{
				"history-000000": {Data: histBytes},
				customStatusKey: {
					Data: nil,
					ETag: tc.customStatusETag,
				},
				propagatedHistoryKey: {
					Data: nil,
					ETag: tc.propagatedHistoryETag,
				},
			}

			store := statefake.New().
				WithGetFn(func(_ context.Context, req *api.GetStateRequest, _ bool) (*api.StateResponse, error) {
					if req.Key == MetadataKey {
						return &api.StateResponse{Data: metaBytes}, nil
					}
					return &api.StateResponse{}, nil
				}).
				WithGetBulkFn(func(_ context.Context, req *api.GetBulkStateRequest, _ bool) (api.BulkStateResponse, error) {
					out := api.BulkStateResponse{}
					for _, k := range req.Keys {
						out[k] = bulk[k]
					}
					return out, nil
				})

			got, err := LoadWorkflowState(t.Context(), store, actorID, Options{
				WorkflowActorType: "workflow",
				ActivityActorType: "activity",
			})
			require.NoError(t, err)
			require.NotNil(t, got)

			assert.Equal(t, tc.wantCustomStatusPersisted, got.customStatusPersisted,
				"customStatusPersisted")
			assert.Equal(t, tc.wantPropagatedHistPersisted, got.propagatedHistoryPersisted,
				"propagatedHistoryPersisted")

			req, err := got.GetPurgeRequest(actorID)
			require.NoError(t, err)

			deleteKeys := make(map[string]bool)
			for _, op := range req.Operations {
				if op.Operation == api.Delete {
					if d, ok := op.Request.(api.TransactionalDelete); ok {
						deleteKeys[d.Key] = true
					}
				}
			}

			assert.Equal(t, tc.wantCustomStatusInPurge, deleteKeys[customStatusKey],
				"customStatus delete in purge")
			assert.Equal(t, tc.wantPropagatedHistInPurge, deleteKeys[propagatedHistoryKey],
				"propagated-history delete in purge")
			assert.True(t, deleteKeys[MetadataKey], "metadata delete must always be in purge")
		})
	}
}

func TestGetSaveRequest_MetadataIncludesSigningLengths(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToHistory(testEvent(0))
	s.AddSigningCertificate(&backend.SigningCertificate{Certificate: []byte("cert")})
	addSig(t, s, &backend.HistorySignature{Signature: []byte("sig")})

	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	// Find and unmarshal the metadata operation.
	var metadataBytes []byte
	for _, op := range req.Operations {
		if op.Operation == api.Upsert {
			if u, ok := op.Request.(api.TransactionalUpsert); ok {
				if u.Key == "metadata" {
					metadataBytes, _ = u.Value.([]byte)
					break
				}
			}
		}
	}

	require.NotEmpty(t, metadataBytes)

	var meta backend.BackendWorkflowStateMetadata
	require.NoError(t, proto.Unmarshal(metadataBytes, &meta))

	assert.Equal(t, uint64(1), meta.GetHistoryLength())
	assert.Equal(t, uint64(1), meta.GetSigningCertificateLength())
	assert.Equal(t, uint64(1), meta.GetSignatureLength())
}

// TestGetSaveRequest_MetadataETag asserts that the cached metadata ETag is
// the version anchor for the whole save: it flows onto the metadata Upsert
// when set, and is omitted (blind upsert semantics) when nil. The two cases
// correspond to the steady-state save-after-load path and the first-save /
// post-invalidation path respectively.
func TestGetSaveRequest_MetadataETag(t *testing.T) {
	t.Parallel()

	findMetadataUpsert := func(t *testing.T, req *api.TransactionalRequest) api.TransactionalUpsert {
		t.Helper()
		for _, op := range req.Operations {
			if op.Operation != api.Upsert {
				continue
			}
			u, ok := op.Request.(api.TransactionalUpsert)
			if !ok {
				continue
			}
			if u.Key == MetadataKey {
				return u
			}
		}
		t.Fatalf("metadata upsert not found in save request")
		return api.TransactionalUpsert{}
	}

	t.Run("etag set is attached to metadata upsert", func(t *testing.T) {
		t.Parallel()

		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		etag := "abc-123"
		s.SetMetadataETag(&etag)

		req, err := s.GetSaveRequest("actor1")
		require.NoError(t, err)

		u := findMetadataUpsert(t, req)
		require.NotNil(t, u.ETag, "metadata upsert must carry the cached ETag when one is known")
		assert.Equal(t, etag, *u.ETag)
	})

	t.Run("nil etag falls through to blind upsert", func(t *testing.T) {
		t.Parallel()

		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		// metadataETag intentionally left nil (brand-new workflow / post-
		// invalidation reload).

		req, err := s.GetSaveRequest("actor1")
		require.NoError(t, err)

		u := findMetadataUpsert(t, req)
		assert.Nil(t, u.ETag, "no ETag means no version check - blind upsert")
	})
}

func tamperMarkerEvent() *backend.HistoryEvent {
	return &backend.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionCompleted{
			ExecutionCompleted: &protos.ExecutionCompletedEvent{
				WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED,
				FailureDetails: &protos.TaskFailureDetails{
					ErrorType:    wferrors.ErrorTypeHistoryTampered,
					ErrorMessage: "boom",
				},
			},
		},
	}
}

func TestIsTamperMarker(t *testing.T) {
	t.Parallel()

	t.Run("tamper marker", func(t *testing.T) {
		t.Parallel()
		assert.True(t, IsTamperMarker(tamperMarkerEvent()))
	})

	t.Run("non-tamper failed completion", func(t *testing.T) {
		t.Parallel()
		e := &backend.HistoryEvent{
			EventType: &protos.HistoryEvent_ExecutionCompleted{
				ExecutionCompleted: &protos.ExecutionCompletedEvent{
					WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED,
					FailureDetails: &protos.TaskFailureDetails{ErrorType: "user-failure"},
				},
			},
		}
		assert.False(t, IsTamperMarker(e))
	})

	t.Run("completed without failure details", func(t *testing.T) {
		t.Parallel()
		e := &backend.HistoryEvent{
			EventType: &protos.HistoryEvent_ExecutionCompleted{
				ExecutionCompleted: &protos.ExecutionCompletedEvent{
					WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED,
				},
			},
		}
		assert.False(t, IsTamperMarker(e))
	})

	t.Run("non-completion event", func(t *testing.T) {
		t.Parallel()
		assert.False(t, IsTamperMarker(testEvent(0)))
	})
}

func TestMarkAsTamperFailed_AppendsMarkerAndPersists(t *testing.T) {
	t.Parallel()

	prior := NewState(testOpts())
	prior.AddToHistory(testEvent(0))
	prior.AddToHistory(testEvent(1))
	prior.ResetChangeTracking()

	var saved *api.TransactionalRequest
	store := statefake.New().WithTransactionalStateOperationFn(
		func(_ context.Context, _ bool, req *api.TransactionalRequest, _ bool) error {
			saved = req
			return nil
		},
	)

	got, err := MarkAsTamperFailed(t.Context(), store, "wf-1", testOpts(), prior, errors.New("chain broken"), nil)
	require.NoError(t, err)
	require.NotNil(t, got)

	require.Len(t, got.History, 3, "marker should be appended to existing history")
	last := got.History[len(got.History)-1]
	assert.True(t, IsTamperMarker(last))
	assert.Equal(t, "chain broken", last.GetExecutionCompleted().GetFailureDetails().GetErrorMessage())

	// First two events must be unchanged.
	assert.Equal(t, int32(0), got.History[0].GetEventId())
	assert.Equal(t, int32(1), got.History[1].GetEventId())

	// No new signatures or certs are written — the marker is intentionally unsigned.
	assert.Empty(t, got.Signatures)
	assert.Empty(t, got.SigningCertificates)

	// Persistence happened: an upsert at history-000002 must be present.
	require.NotNil(t, saved)
	var foundMarkerUpsert bool
	for _, op := range saved.Operations {
		if op.Operation != api.Upsert {
			continue
		}
		u, ok := op.Request.(api.TransactionalUpsert)
		if !ok {
			continue
		}
		if u.Key == "history-000002" {
			foundMarkerUpsert = true
		}
	}
	assert.True(t, foundMarkerUpsert, "expected upsert for the appended marker history key")
}

func TestMarkAsTamperFailed_Idempotent(t *testing.T) {
	t.Parallel()

	prior := NewState(testOpts())
	prior.AddToHistory(testEvent(0))
	prior.AddToHistory(tamperMarkerEvent())
	prior.ResetChangeTracking()

	var writes int
	store := statefake.New().WithTransactionalStateOperationFn(
		func(_ context.Context, _ bool, _ *api.TransactionalRequest, _ bool) error {
			writes++
			return nil
		},
	)

	got, err := MarkAsTamperFailed(t.Context(), store, "wf-1", testOpts(), prior, errors.New("ignored"), nil)
	require.NoError(t, err)
	assert.Same(t, prior, got)
	assert.Len(t, got.History, 2, "history must not grow when marker already present")
	assert.Equal(t, 0, writes, "no store write should happen when already marked")
}

func TestMarkAsTamperFailed_NilPriorCreatesFreshState(t *testing.T) {
	t.Parallel()

	store := statefake.New()

	got, err := MarkAsTamperFailed(t.Context(), store, "wf-1", testOpts(), nil, errors.New("no prior"), nil)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got.History, 1)
	assert.True(t, IsTamperMarker(got.History[0]))
}

// TestLoadWorkflowState_TamperMarkerBypassesConfigurationError exercises
// the bypass added so previously tamper-marked workflows remain loadable
// after a host config change (e.g. signing was disabled). The signing
// enforcement checks must short-circuit when the loaded history ends in
// a tamper marker so the FAILED status still surfaces.
func TestLoadWorkflowState_TamperMarkerBypassesConfigurationError(t *testing.T) {
	t.Parallel()

	const actorID = "wf-tampered"

	// Build a state with a signature plus a tamper marker as the last
	// history event, then persist it through a fake store.
	store := statefake.New()
	bulk := map[string][]byte{}
	store = store.
		WithGetFn(func(_ context.Context, req *api.GetStateRequest, _ bool) (*api.StateResponse, error) {
			if v, ok := bulk[req.Key]; ok {
				return &api.StateResponse{Data: v}, nil
			}
			return &api.StateResponse{}, nil
		}).
		WithGetBulkFn(func(_ context.Context, req *api.GetBulkStateRequest, _ bool) (api.BulkStateResponse, error) {
			out := api.BulkStateResponse{}
			for _, k := range req.Keys {
				if v, ok := bulk[k]; ok {
					out[k] = api.BulkStateEntry{Data: v}
				}
			}
			return out, nil
		}).
		WithTransactionalStateOperationFn(func(_ context.Context, _ bool, req *api.TransactionalRequest, _ bool) error {
			for _, op := range req.Operations {
				if op.Operation == api.Upsert {
					u := op.Request.(api.TransactionalUpsert)
					bulk[u.Key] = u.Value.([]byte)
				}
			}
			return nil
		})

	histEvt := testEvent(0)
	histBytes, err := proto.Marshal(histEvt)
	require.NoError(t, err)
	bulk["history-000000"] = histBytes

	markerBytes, err := proto.Marshal(tamperMarkerEvent())
	require.NoError(t, err)
	bulk["history-000001"] = markerBytes

	sig := &backend.HistorySignature{StartEventIndex: 0, EventCount: 1, Signature: []byte("sig")}
	sigBytes, err := proto.Marshal(sig)
	require.NoError(t, err)
	bulk["signature-000000"] = sigBytes

	cert := &backend.SigningCertificate{Certificate: []byte("cert")}
	certBytes, err := proto.Marshal(cert)
	require.NoError(t, err)
	bulk["sigcert-000000"] = certBytes

	metaBytes, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{
		HistoryLength:            2,
		SignatureLength:          1,
		SigningCertificateLength: 1,
		Generation:               1,
	})
	require.NoError(t, err)
	bulk["metadata"] = metaBytes

	// Load with no signer / no app ID — the configuration that would
	// normally yield a ConfigurationError. The tamper marker must
	// short-circuit the check so the load succeeds.
	got, err := LoadWorkflowState(t.Context(), store, actorID, Options{
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
	})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got.History, 2)
	assert.True(t, IsTamperMarker(got.History[1]))
}

// --- External signing certificate table ---
func extCertDigest(b byte) []byte {
	d := make([]byte, 32)
	for i := range d {
		d[i] = b
	}
	return d
}

func TestAddExternalCert_AppendsAndTracks(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	idx, err := s.AddExternalCert(extCertDigest(0xAA), []byte("cert-bytes-A"))
	require.NoError(t, err)
	assert.Equal(t, uint64(0), idx)
	require.Len(t, s.ExternalSigningCertificates, 1)
	assert.Equal(t, []byte("cert-bytes-A"), s.ExternalSigningCertificates[0].GetCertificate())
	assert.Equal(t, extCertDigest(0xAA), s.ExternalSigningCertificates[0].GetDigest())
	assert.Equal(t, 1, s.externalSigningCertificatesAddedCount)
}

func TestAddExternalCert_DedupsByDigest(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	i1, err := s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	require.NoError(t, err)
	i2, err := s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	require.NoError(t, err)
	i3, err := s.AddExternalCert(extCertDigest(0xBB), []byte("cert-B"))
	require.NoError(t, err)
	i4, err := s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	require.NoError(t, err)

	assert.Equal(t, uint64(0), i1)
	assert.Equal(t, uint64(0), i2, "same digest must return existing index")
	assert.Equal(t, uint64(1), i3, "new digest must get next index")
	assert.Equal(t, uint64(0), i4, "repeated digest must still return existing index")

	assert.Len(t, s.ExternalSigningCertificates, 2, "duplicates must not grow the table")
	assert.Equal(t, 2, s.externalSigningCertificatesAddedCount, "counter must reflect unique additions only")
}

func TestAddExternalCert_ErrorsOnWrongDigestLength(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	_, err := s.AddExternalCert([]byte{1, 2, 3}, []byte("cert"))
	require.Error(t, err)
}

func TestAddExternalCert_CopiesDigestBytes(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	digest := extCertDigest(0xCC)
	_, err := s.AddExternalCert(digest, []byte("cert"))
	require.NoError(t, err)

	// Mutating the caller's buffer must not change stored state.
	digest[0] = 0xFF

	assert.Equal(t, extCertDigest(0xCC), s.ExternalSigningCertificates[0].GetDigest())
}

func TestAddExternalCert_CopiesCertificateBytes(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	cert := []byte("cert-original")
	_, err := s.AddExternalCert(extCertDigest(0xDD), cert)
	require.NoError(t, err)

	// Mutating the caller's cert buffer must not affect stored state.
	cert[0] = 'X'

	assert.Equal(t, []byte("cert-original"), s.ExternalSigningCertificates[0].GetCertificate())
}

func TestLookupExternalCert_Found(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	_, err := s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	require.NoError(t, err)
	_, err = s.AddExternalCert(extCertDigest(0xBB), []byte("cert-B"))
	require.NoError(t, err)

	cert, idx, ok := s.LookupExternalCert(extCertDigest(0xBB))
	require.True(t, ok)
	assert.Equal(t, uint64(1), idx)
	assert.Equal(t, []byte("cert-B"), cert.GetCertificate())
}

func TestLookupExternalCert_NotFound(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))

	cert, idx, ok := s.LookupExternalCert(extCertDigest(0xCC))
	assert.False(t, ok)
	assert.Nil(t, cert)
	assert.Equal(t, uint64(0), idx)
}

func TestReset_ClearsExternalCerts(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	s.AddExternalCert(extCertDigest(0xBB), []byte("cert-B"))

	s.Reset()

	assert.Empty(t, s.ExternalSigningCertificates)
	assert.Nil(t, s.externalCertDigestIndex)
	assert.Equal(t, 2, s.externalSigningCertificatesRemovedCount)
	assert.Equal(t, 0, s.externalSigningCertificatesAddedCount)
}

func TestApplyRuntimeStateChanges_CANClearsExternalCerts(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	s.AddExternalCert(extCertDigest(0xBB), []byte("cert-B"))

	s.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{
		ContinuedAsNew: true,
	})

	assert.Empty(t, s.ExternalSigningCertificates)
	assert.Nil(t, s.externalCertDigestIndex)
	assert.Equal(t, 2, s.externalSigningCertificatesRemovedCount)
}

func TestGetSaveRequest_ExternalCertOperations(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToHistory(testEvent(0))
	s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	s.AddExternalCert(extCertDigest(0xBB), []byte("cert-B"))

	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	upsertKeys := make(map[string]bool)
	for _, op := range req.Operations {
		if op.Operation == api.Upsert {
			if u, ok := op.Request.(api.TransactionalUpsert); ok {
				upsertKeys[u.Key] = true
			}
		}
	}

	assert.True(t, upsertKeys["ext-sigcert-000000"], "expected ext-sigcert-000000 upsert")
	assert.True(t, upsertKeys["ext-sigcert-000001"], "expected ext-sigcert-000001 upsert")
}

func TestGetSaveRequest_DeletesExternalCertsOnReset(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToHistory(testEvent(0))
	s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	s.AddExternalCert(extCertDigest(0xBB), []byte("cert-B"))

	s.Reset()
	s.AddToHistory(testEvent(0))

	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	deleteKeys := make(map[string]bool)
	for _, op := range req.Operations {
		if op.Operation == api.Delete {
			if d, ok := op.Request.(api.TransactionalDelete); ok {
				deleteKeys[d.Key] = true
			}
		}
	}

	assert.True(t, deleteKeys["ext-sigcert-000000"], "expected ext-sigcert-000000 delete")
	assert.True(t, deleteKeys["ext-sigcert-000001"], "expected ext-sigcert-000001 delete")
}

func TestGetPurgeRequest_IncludesExternalCerts(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToHistory(testEvent(0))
	s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	s.AddExternalCert(extCertDigest(0xBB), []byte("cert-B"))

	req, err := s.GetPurgeRequest("actor1")
	require.NoError(t, err)

	deleteKeys := make(map[string]bool)
	for _, op := range req.Operations {
		if op.Operation == api.Delete {
			if d, ok := op.Request.(api.TransactionalDelete); ok {
				deleteKeys[d.Key] = true
			}
		}
	}

	assert.True(t, deleteKeys["ext-sigcert-000000"])
	assert.True(t, deleteKeys["ext-sigcert-000001"])
}

func TestSetLoadedExternalCerts_PopulatesSliceAndDigestIndex(t *testing.T) {
	t.Parallel()

	// Use real SHA-256 digests so the integrity check passes.
	certA := []byte("cert-A")
	certB := []byte("cert-B")
	digestA := sha256Sum(certA)
	digestB := sha256Sum(certB)

	s := NewState(testOpts())
	require.NoError(t, s.setLoadedExternalCerts([]*backend.ExternalSigningCertificate{
		{Digest: digestA, Certificate: certA},
		{Digest: digestB, Certificate: certB},
	}))

	require.Len(t, s.ExternalSigningCertificates, 2)

	gotA, idxA, okA := s.LookupExternalCert(digestA)
	require.True(t, okA)
	assert.Equal(t, uint64(0), idxA)
	assert.Equal(t, certA, gotA.GetCertificate())

	gotB, idxB, okB := s.LookupExternalCert(digestB)
	require.True(t, okB)
	assert.Equal(t, uint64(1), idxB)
	assert.Equal(t, certB, gotB.GetCertificate())
}

func TestSetLoadedExternalCerts_RejectsDigestMismatch(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	// Stored digest does not match sha256(cert) - simulates state store
	// tampering or corruption.
	err := s.setLoadedExternalCerts([]*backend.ExternalSigningCertificate{
		{Digest: extCertDigest(0xAA), Certificate: []byte("cert-A")},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "stored digest does not match")

	// State is left in a clean state - no partial population.
	assert.Empty(t, s.ExternalSigningCertificates)
	assert.Nil(t, s.externalCertDigestIndex)
}

func TestSetLoadedExternalCerts_EmptyInputClearsState(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())
	s.AddExternalCert(extCertDigest(0xAA), []byte("cert"))

	require.NoError(t, s.setLoadedExternalCerts(nil))
	assert.Empty(t, s.ExternalSigningCertificates)
	assert.Nil(t, s.externalCertDigestIndex)
}

func TestGetSaveRequest_MetadataIncludesExternalCertLength(t *testing.T) {
	t.Parallel()

	s := NewState(testOpts())

	s.AddToHistory(testEvent(0))
	s.AddExternalCert(extCertDigest(0xAA), []byte("cert-A"))
	s.AddExternalCert(extCertDigest(0xBB), []byte("cert-B"))

	req, err := s.GetSaveRequest("actor1")
	require.NoError(t, err)

	var metadataBytes []byte
	for _, op := range req.Operations {
		if op.Operation == api.Upsert {
			if u, ok := op.Request.(api.TransactionalUpsert); ok {
				if u.Key == "metadata" {
					metadataBytes, _ = u.Value.([]byte)
					break
				}
			}
		}
	}
	require.NotEmpty(t, metadataBytes)

	var meta backend.BackendWorkflowStateMetadata
	require.NoError(t, proto.Unmarshal(metadataBytes, &meta))

	assert.Equal(t, uint64(2), meta.GetExternalSigningCertificateLength())
}

// TestCustomStatusChangeTracking pins the skip-unchanged custom status
// persistence: the first history-bearing save writes the key even when the
// status never changed (so a loader never misses it), an unchanged status is
// omitted from subsequent saves, a changed status is upserted again, and
// ResetChangeTracking clears the dirty flag only when the save it mirrors
// actually wrote the key.
func TestCustomStatusChangeTracking(t *testing.T) {
	t.Parallel()

	hasCustomStatusOp := func(t *testing.T, s *State) bool {
		t.Helper()
		req, err := s.GetSaveRequest("wf-actor")
		require.NoError(t, err)
		for _, op := range req.Operations {
			if up, ok := op.Request.(api.TransactionalUpsert); ok && up.Key == customStatusKey {
				return true
			}
		}
		return false
	}

	t.Run("first history-bearing save writes the key even when unchanged", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		assert.True(t, hasCustomStatusOp(t, s), "a never-persisted status must be written")
	})

	t.Run("unchanged status is omitted once persisted", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		require.True(t, hasCustomStatusOp(t, s))
		s.ResetChangeTracking()
		assert.True(t, s.customStatusPersisted)
		assert.False(t, s.customStatusChanged)

		s.AddToHistory(testEvent(1))
		assert.False(t, hasCustomStatusOp(t, s), "an unchanged persisted status must not be re-written")
	})

	t.Run("changed status is upserted again", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.ResetChangeTracking()

		s.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{
			NewEvents:    []*backend.HistoryEvent{testEvent(1)},
			CustomStatus: wrapperspb.String("phase-2"),
		})
		assert.True(t, s.customStatusChanged)
		assert.True(t, hasCustomStatusOp(t, s), "a changed status must be upserted")
	})

	t.Run("same-value apply does not mark the status changed", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.ResetChangeTracking()

		s.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{
			NewEvents: []*backend.HistoryEvent{testEvent(1)},
		})
		assert.False(t, s.customStatusChanged)
		assert.False(t, hasCustomStatusOp(t, s))
	})

	t.Run("reset does not clear the dirty flag for an inbox-only save", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.ResetChangeTracking()

		// Status changes, but the save that follows carries no history
		// delta (inbox-only save): GetSaveRequest omits the status key, so
		// ResetChangeTracking must keep the dirty flag for the next
		// history-bearing save.
		s.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{
			CustomStatus: wrapperspb.String("phase-2"),
		})
		require.False(t, hasCustomStatusOp(t, s), "inbox-only saves must not write the status")
		s.ResetChangeTracking()
		assert.True(t, s.customStatusChanged, "dirty flag must survive a save that did not write the key")

		s.AddToHistory(testEvent(1))
		assert.True(t, hasCustomStatusOp(t, s), "the next history-bearing save must write the changed status")
	})
}

func TestGetSaveRequest_ParentNotify(t *testing.T) {
	t.Parallel()

	ops := func(t *testing.T, s *State) (upserts, deletes map[string]bool) {
		t.Helper()
		req, err := s.GetSaveRequest("actor1")
		require.NoError(t, err)
		upserts, deletes = map[string]bool{}, map[string]bool{}
		for _, op := range req.Operations {
			switch r := op.Request.(type) {
			case api.TransactionalUpsert:
				upserts[r.Key] = true
			case api.TransactionalDelete:
				deletes[r.Key] = true
			}
		}
		return upserts, deletes
	}

	t.Run("pending marker rides the save", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.SetParentNotifyPending(true)
		upserts, _ := ops(t, s)
		assert.True(t, upserts[ParentNotifyKey])

		s.ResetChangeTracking()
		assert.True(t, s.parentNotifyPersisted)
		s.SetParentNotifyPending(false)
		_, deletes := ops(t, s)
		assert.True(t, deletes[ParentNotifyKey], "clearing a persisted marker deletes the row")
	})

	t.Run("clearing an absent marker writes nothing", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.SetParentNotifyPending(false)
		upserts, deletes := ops(t, s)
		assert.False(t, upserts[ParentNotifyKey])
		assert.False(t, deletes[ParentNotifyKey])
	})

	t.Run("reset clears a persisted marker", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.SetParentNotifyPending(true)
		s.ResetChangeTracking()
		s.Reset()
		assert.False(t, s.ParentNotifyPending)
		_, deletes := ops(t, s)
		assert.True(t, deletes[ParentNotifyKey])
	})

	t.Run("purge deletes a persisted marker only", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		req, err := s.GetPurgeRequest("actor1")
		require.NoError(t, err)
		assert.Len(t, req.Operations, 1)

		s.SetParentNotifyPending(true)
		s.ResetChangeTracking()
		req, err = s.GetPurgeRequest("actor1")
		require.NoError(t, err)
		assert.Len(t, req.Operations, 2)
		assert.Equal(t, ParentNotifyKey, req.Operations[0].Request.(api.TransactionalDelete).Key)
	})
}

func TestGetSaveRequest_MetadataETagLost(t *testing.T) {
	t.Parallel()

	t.Run("new state blind upserts", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		_, err := s.GetSaveRequest("actor1")
		require.NoError(t, err)
	})

	t.Run("etag seen then lost refuses the save", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		etag := "v1"
		s.SetMetadataETag(&etag)
		s.SetMetadataETag(nil)
		_, err := s.GetSaveRequest("actor1")
		require.ErrorIs(t, err, ErrMetadataETagLost)
	})

	t.Run("store without etags keeps blind upserts", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.SetMetadataETag(nil)
		_, err := s.GetSaveRequest("actor1")
		require.NoError(t, err)
	})
}

func TestGetSaveRequest_CreationInput(t *testing.T) {
	t.Parallel()

	parent := &protos.ParentInstanceInfo{WorkflowInstance: &protos.WorkflowInstance{InstanceId: "p", ExecutionId: wrapperspb.String("pe")}}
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

	t.Run("kept from the first ContinueAsNew, stamped with the creating parent, dropped by Reset", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.setCreationInput(wrapperspb.String(`"in"`), parent)
		upserts, _ := ops(t, s)
		var row creationInputRow
		require.NoError(t, json.Unmarshal(upserts[creationInputKey], &row))
		assert.Equal(t, `"in"`, row.Input)
		assert.Equal(t, creationParent{InstanceID: "p", ExecutionID: "pe"}, row.creationParent)
		assert.True(t, s.CreationInputFor(parent))
		assert.False(t, s.CreationInputFor(&protos.ParentInstanceInfo{WorkflowInstance: &protos.WorkflowInstance{InstanceId: "p", ExecutionId: wrapperspb.String("other")}}))

		s.ResetChangeTracking()
		assert.True(t, s.creationInputPersisted)
		s.Reset()
		assert.Nil(t, s.CreationInput)
		_, deletes := ops(t, s)
		assert.True(t, deletes[creationInputKey], "a recreate drops the previous instance's creation input")
	})

	t.Run("a nil input is recorded as empty", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.setCreationInput(nil, parent)
		require.NotNil(t, s.CreationInput)
		upserts, _ := ops(t, s)
		_, ok := upserts[creationInputKey]
		assert.True(t, ok)
	})

	t.Run("recorded at creation for a signed child, survives ContinueAsNew", func(t *testing.T) {
		t.Parallel()
		opts := testOpts()
		opts.Signer = &signer.Signer{}
		s := NewState(opts)
		s.KeepCreationInput(&protos.ExecutionStartedEvent{Name: "child", Input: wrapperspb.String(`"first"`), ParentInstance: parent})
		assert.Equal(t, `"first"`, s.CreationInput.GetValue())
		assert.True(t, s.CreationInputFor(parent))
		s.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{ContinuedAsNew: true, NewEvents: []*protos.HistoryEvent{{EventId: -1, EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
			Name: "child", Input: wrapperspb.String(`"second"`), ParentInstance: parent,
		}}}}})
		assert.Equal(t, `"first"`, s.CreationInput.GetValue(), "ContinueAsNew does not touch it")
	})

	t.Run("nothing is inferred at ContinueAsNew", func(t *testing.T) {
		t.Parallel()
		opts := testOpts()
		opts.Signer = &signer.Signer{}
		s := NewState(opts)
		// A child created before the input was recorded: the current start
		// event may already carry a continued input, so it is not trusted.
		s.AddToHistory(&protos.HistoryEvent{EventId: -1, EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
			Name: "child", Input: wrapperspb.String(`"second"`), ParentInstance: parent,
		}}})
		s.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{ContinuedAsNew: true})
		assert.Nil(t, s.CreationInput)
	})

	t.Run("a root workflow or an unsigned child keeps nothing", func(t *testing.T) {
		t.Parallel()
		signed := testOpts()
		signed.Signer = &signer.Signer{}
		root := NewState(signed)
		root.KeepCreationInput(&protos.ExecutionStartedEvent{Name: "root", Input: wrapperspb.String("x")})
		assert.Nil(t, root.CreationInput)
		unsigned := NewState(testOpts())
		unsigned.KeepCreationInput(&protos.ExecutionStartedEvent{Name: "child", Input: wrapperspb.String("x"), ParentInstance: parent})
		assert.Nil(t, unsigned.CreationInput, "only the attestation reads it")
	})

	t.Run("a legacy unstamped row is adopted for the current creation and rewritten", func(t *testing.T) {
		t.Parallel()
		legacy, err := proto.Marshal(wrapperspb.String(`"first"`))
		require.NoError(t, err)
		startRow, err := proto.Marshal(&protos.HistoryEvent{EventId: -1, EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
			Name: "child", Input: wrapperspb.String(`"second"`), ParentInstance: parent,
		}}})
		require.NoError(t, err)
		meta, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{Generation: 1, HistoryLength: 1})
		require.NoError(t, err)
		etag := "e"
		st := statefake.New().
			WithGetFn(func(_ context.Context, req *api.GetStateRequest, _ bool) (*api.StateResponse, error) {
				if req.Key == MetadataKey {
					return &api.StateResponse{Data: meta, ETag: &etag}, nil
				}
				return &api.StateResponse{}, nil
			}).
			WithGetBulkFn(func(_ context.Context, req *api.GetBulkStateRequest, _ bool) (api.BulkStateResponse, error) {
				res := make(api.BulkStateResponse, len(req.Keys))
				for _, k := range req.Keys {
					switch k {
					case "history-000000":
						res[k] = api.BulkStateEntry{Data: startRow, ETag: &etag}
					case creationInputKey:
						res[k] = api.BulkStateEntry{Data: legacy, ETag: &etag}
					default:
						res[k] = api.BulkStateEntry{}
					}
				}
				return res, nil
			})
		s, err := loadWorkflowStateOnce(t.Context(), st, "actor1", testOpts())
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Equal(t, `"first"`, s.CreationInput.GetValue())
		assert.True(t, s.CreationInputFor(parent), "stamped with the current creation")
		upserts, _ := ops(t, s)
		var row creationInputRow
		require.NoError(t, json.Unmarshal(upserts[creationInputKey], &row), "the next save rewrites the row stamped")
		assert.Equal(t, `"first"`, row.Input)
	})

	t.Run("a legacy unstamped row on a root workflow is dropped", func(t *testing.T) {
		t.Parallel()
		legacy, err := proto.Marshal(wrapperspb.String(`"x"`))
		require.NoError(t, err)
		startRow, err := proto.Marshal(&protos.HistoryEvent{EventId: -1, EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{Name: "root"}}})
		require.NoError(t, err)
		meta, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{Generation: 1, HistoryLength: 1})
		require.NoError(t, err)
		etag := "e"
		st := statefake.New().
			WithGetFn(func(_ context.Context, req *api.GetStateRequest, _ bool) (*api.StateResponse, error) {
				if req.Key == MetadataKey {
					return &api.StateResponse{Data: meta, ETag: &etag}, nil
				}
				return &api.StateResponse{}, nil
			}).
			WithGetBulkFn(func(_ context.Context, req *api.GetBulkStateRequest, _ bool) (api.BulkStateResponse, error) {
				res := make(api.BulkStateResponse, len(req.Keys))
				for _, k := range req.Keys {
					switch k {
					case "history-000000":
						res[k] = api.BulkStateEntry{Data: startRow, ETag: &etag}
					case creationInputKey:
						res[k] = api.BulkStateEntry{Data: legacy, ETag: &etag}
					default:
						res[k] = api.BulkStateEntry{}
					}
				}
				return res, nil
			})
		s, err := loadWorkflowStateOnce(t.Context(), st, "actor1", testOpts())
		require.NoError(t, err)
		assert.Nil(t, s.CreationInput)
		_, deletes := ops(t, s)
		assert.True(t, deletes[creationInputKey], "the next save deletes the orphan")
	})

	t.Run("purge deletes a persisted creation input", func(t *testing.T) {
		t.Parallel()
		s := NewState(testOpts())
		s.AddToHistory(testEvent(0))
		s.setCreationInput(wrapperspb.String("x"), parent)
		s.ResetChangeTracking()
		req, err := s.GetPurgeRequest("actor1")
		require.NoError(t, err)
		var deleted bool
		for _, op := range req.Operations {
			if d, ok := op.Request.(api.TransactionalDelete); ok && d.Key == creationInputKey {
				deleted = true
			}
		}
		assert.True(t, deleted)
	})
}
