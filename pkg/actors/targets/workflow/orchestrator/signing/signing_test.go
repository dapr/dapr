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

package signing

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net/url"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/actors/api"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/historysigning"
	"github.com/dapr/kit/crypto/spiffe/signer"
	"github.com/dapr/kit/crypto/spiffe/trustanchors/fake"
)

func generateTestCert(t *testing.T) ([]byte, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(2126, 1, 1, 0, 0, 0, 0, time.UTC),
		URIs:         []*url.URL{{Scheme: "spiffe", Host: "example.org", Path: "/ns/default/app-a"}},
	}

	certDER, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
	require.NoError(t, err)
	return certDER, priv
}

func testSigner(t *testing.T, certDER []byte, key ed25519.PrivateKey) *signer.Signer {
	t.Helper()
	return testSignerWithTrust(t, certDER, key, false)
}

func testSignerWithTrust(t *testing.T, certDER []byte, key ed25519.PrivateKey, withTrustAnchors bool) *signer.Signer {
	t.Helper()
	certs, err := x509.ParseCertificates(certDER)
	require.NoError(t, err)
	id, err := x509svid.IDFromCert(certs[0])
	require.NoError(t, err)
	source := &staticSVIDSource{svid: &x509svid.SVID{
		ID:           id,
		Certificates: certs,
		PrivateKey:   key,
	}}
	if withTrustAnchors {
		return signer.New(source, fake.New(certs...))
	}
	return signer.New(source, nil)
}

type staticSVIDSource struct {
	svid *x509svid.SVID
}

func (s *staticSVIDSource) GetX509SVID() (*x509svid.SVID, error) {
	return s.svid, nil
}

func testState(events ...*backend.HistoryEvent) *wfenginestate.State {
	s := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "test-app",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
	})
	for _, e := range events {
		s.AddToHistory(e)
	}
	return s
}

func testHistoryEvent(id int32) *backend.HistoryEvent {
	return &backend.HistoryEvent{
		EventId:   id,
		Timestamp: timestamppb.New(time.Date(2026, 3, 18, 12, 0, int(id), 0, time.UTC)),
		EventType: &protos.HistoryEvent_WorkflowStarted{
			WorkflowStarted: &protos.WorkflowStartedEvent{},
		},
	}
}

func TestSignNewEvents_NilCrypto(t *testing.T) {
	t.Parallel()

	o := &Signing{Signer: nil}
	s := testState(testHistoryEvent(0))

	err := o.SignNewEvents(s)
	require.NoError(t, err)

	assert.Empty(t, s.Signatures)
	assert.Empty(t, s.SigningCertificates)
}

func TestSignNewEvents_ZeroEvents(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	o := &Signing{Signer: testSigner(t, certDER, priv)}
	// Start with history already persisted (no pending additions) by
	// clearing change tracking, mirroring a freshly-loaded state.
	s := testState(testHistoryEvent(0))
	s.ResetChangeTracking()

	err := o.SignNewEvents(s)
	require.NoError(t, err)

	assert.Empty(t, s.Signatures)
	assert.Empty(t, s.SigningCertificates)
}

func TestSignNewEvents_SignsAndAppends(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	o := &Signing{Signer: testSigner(t, certDER, priv)}

	events := []*backend.HistoryEvent{
		testHistoryEvent(0),
		testHistoryEvent(1),
		testHistoryEvent(2),
	}
	s := testState(events...)

	err := o.SignNewEvents(s)
	require.NoError(t, err)

	assert.Len(t, s.Signatures, 1)
	assert.Len(t, s.SigningCertificates, 1)

	sig := s.Signatures[0]
	assert.Equal(t, uint64(0), sig.GetStartEventIndex())
	assert.Equal(t, uint64(3), sig.GetEventCount())
	assert.Nil(t, sig.GetPreviousSignatureDigest())
}

func TestSignNewEvents_ChainsToExistingSignature(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	o := &Signing{Signer: testSigner(t, certDER, priv)}

	// First batch: sign 2 events.
	events := []*backend.HistoryEvent{
		testHistoryEvent(0),
		testHistoryEvent(1),
	}
	s := testState(events...)

	err := o.SignNewEvents(s)
	require.NoError(t, err)
	require.Len(t, s.Signatures, 1)
	require.Len(t, s.SigningCertificates, 1)

	// Simulate the post-save reset that the orchestrator performs in the
	// real flow, then append a new event so only it counts as pending.
	s.ResetChangeTracking()
	s.AddToHistory(testHistoryEvent(2))

	err = o.SignNewEvents(s)
	require.NoError(t, err)

	require.Len(t, s.Signatures, 2)
	// Certificate should be reused.
	assert.Len(t, s.SigningCertificates, 1)

	sig2 := s.Signatures[1]
	assert.Equal(t, uint64(2), sig2.GetStartEventIndex())
	assert.Equal(t, uint64(1), sig2.GetEventCount())
	assert.NotNil(t, sig2.GetPreviousSignatureDigest())
}

func TestSignNewEvents_SetsMarshaledNewHistory(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	o := &Signing{Signer: testSigner(t, certDER, priv)}

	events := []*backend.HistoryEvent{
		testHistoryEvent(0),
		testHistoryEvent(1),
	}
	s := testState(events...)

	err := o.SignNewEvents(s)
	require.NoError(t, err)

	// Verify the marshaled bytes were set by checking GetSaveRequest produces
	// upserts for history keys with the correct deterministic bytes.
	req, err := s.GetSaveRequest("test")
	require.NoError(t, err)

	for i, e := range events {
		expected, merr := historysigning.MarshalEvent(e)
		require.NoError(t, merr)

		key := fmt.Sprintf("history-%06d", i)
		found := false
		for _, op := range req.Operations {
			if op.Operation == api.Upsert {
				if u, ok := op.Request.(api.TransactionalUpsert); ok {
					if u.Key == key {
						assert.Equal(t, expected, u.Value, "history event %d bytes should match deterministic marshal", i)
						found = true
						break
					}
				}
			}
		}
		assert.True(t, found, "expected upsert for %s", key)
	}
}

func TestSignNewEvents_VerifiesWithHistorySigning(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sig := testSigner(t, certDER, priv)
	o := &Signing{Signer: sig}

	events := []*backend.HistoryEvent{
		testHistoryEvent(0),
		testHistoryEvent(1),
		testHistoryEvent(2),
	}
	st := testState(events...)

	err := o.SignNewEvents(st)
	require.NoError(t, err)

	// Independently verify the signature using historysigning.VerifySignature.
	rawEvents := make([][]byte, len(events))
	for i, e := range events {
		rawEvents[i], err = historysigning.MarshalEvent(e)
		require.NoError(t, err)
	}

	err = historysigning.VerifySignature(sig, st.Signatures[0], st.SigningCertificates, rawEvents, nil)
	require.NoError(t, err)
}

// TestSignNewEvents_RoundTripDeterminism verifies that signatures survive a
// full sign → save → load → verify cycle. The saved raw bytes must be
// preserved exactly so that chain linking digests remain valid.
func TestSignNewEvents_RoundTripDeterminism(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)
	o := &Signing{Signer: sgn}

	// Sign two batches to test chain linking across a save cycle.
	events := []*backend.HistoryEvent{
		testHistoryEvent(0),
		testHistoryEvent(1),
	}
	st := testState(events...)

	err := o.SignNewEvents(st)
	require.NoError(t, err)
	require.Len(t, st.Signatures, 1)
	require.Len(t, st.RawSignatures, 1)

	// Build save request: this is what goes to the state store.
	req, err := st.GetSaveRequest("test-actor")
	require.NoError(t, err)

	// Extract the persisted bytes for signatures, certs, and history.
	savedBytes := make(map[string][]byte)
	for _, op := range req.Operations {
		if op.Operation == api.Upsert {
			if u, ok := op.Request.(api.TransactionalUpsert); ok {
				if v, ok := u.Value.([]byte); ok {
					savedBytes[u.Key] = v
				}
			}
		}
	}

	// Verify signature bytes were saved.
	sigBytes, ok := savedBytes["signature-000000"]
	require.True(t, ok, "signature-000000 should be in save request")
	assert.Equal(t, st.RawSignatures[0], sigBytes,
		"saved bytes must match RawSignatures exactly")

	// Simulate a load: unmarshal signature from saved bytes and verify chain.
	var loadedSig backend.HistorySignature
	require.NoError(t, proto.Unmarshal(sigBytes, &loadedSig))

	// Reconstruct raw events from saved history bytes.
	var rawEvents [][]byte
	for i := 0; ; i++ {
		key := fmt.Sprintf("history-%06d", i)
		b, exists := savedBytes[key]
		if !exists {
			break
		}
		rawEvents = append(rawEvents, b)
	}
	require.Len(t, rawEvents, 2)

	// Verify chain using loaded raw bytes (same as LoadWorkflowState would).
	_, err = historysigning.VerifyChain(historysigning.VerifyChainOptions{
		RawSignatures: [][]byte{sigBytes},
		Certs:         st.SigningCertificates,
		AllRawEvents:  rawEvents,
		Signer:        sgn,
	})
	require.NoError(t, err, "signatures must verify after round-trip")

	// Now add a second batch and verify chain linking works with the
	// raw bytes from the first batch. Simulate what LoadWorkflowState
	// does: preserve RawSignatures across the save cycle.
	savedRawSigs := make([][]byte, len(st.RawSignatures))
	copy(savedRawSigs, st.RawSignatures)
	st.ResetChangeTracking()
	// Simulate reload: restore raw signatures as LoadWorkflowState would.
	st.RawSignatures = savedRawSigs
	st.AddToHistory(testHistoryEvent(2))

	err = o.SignNewEvents(st)
	require.NoError(t, err)
	require.Len(t, st.Signatures, 2)
	require.Len(t, st.RawSignatures, 2)

	// Rebuild raw events including the new one.
	newRaw, err := historysigning.MarshalEvent(testHistoryEvent(2))
	require.NoError(t, err)
	rawEvents = append(rawEvents, newRaw)

	// Verify full chain with both signatures.
	_, err = historysigning.VerifyChain(historysigning.VerifyChainOptions{
		RawSignatures: st.RawSignatures,
		Certs:         st.SigningCertificates,
		AllRawEvents:  rawEvents,
		Signer:        sgn,
	})
	require.NoError(t, err, "chained signatures must verify after round-trip")
}

func makeTaskScheduledEvent(eventID int32, name string, input string) *backend.HistoryEvent {
	return &backend.HistoryEvent{
		EventId:   eventID,
		Timestamp: timestamppb.New(time.Date(2026, 3, 18, 12, 0, int(eventID), 0, time.UTC)),
		EventType: &protos.HistoryEvent_TaskScheduled{
			TaskScheduled: &protos.TaskScheduledEvent{
				Name:  name,
				Input: wrapperspb.String(input),
			},
		},
	}
}

func makeChildCreatedEvent(eventID int32, instanceID string, input string) *backend.HistoryEvent {
	return &backend.HistoryEvent{
		EventId:   eventID,
		Timestamp: timestamppb.New(time.Date(2026, 3, 18, 12, 0, int(eventID), 0, time.UTC)),
		EventType: &protos.HistoryEvent_ChildWorkflowInstanceCreated{
			ChildWorkflowInstanceCreated: &protos.ChildWorkflowInstanceCreatedEvent{
				InstanceId: instanceID,
				Input:      wrapperspb.String(input),
			},
		},
	}
}

func TestVerifyInboxAttestation_TamperedActivitySignatureReturnsError(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 7
	st := testState(makeTaskScheduledEvent(taskID, "say", "hello"))

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	att, certChain, err := historysigning.BuildActivityAttestation(sgn, historysigning.ActivityAttestationInput{
		ParentInstanceId:      o.ActorID,
		ParentTaskScheduledId: taskID,
		ActivityName:          "say",
		Input:                 wrapperspb.String("hello"),
		Output:                wrapperspb.String("world"),
		TerminalStatus:        protos.ActivityTerminalStatus_ACTIVITY_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	tamperedSig := make([]byte, len(att.GetSignature()))
	copy(tamperedSig, att.GetSignature())
	tamperedSig[0] ^= 0xFF
	att.Signature = tamperedSig

	e := &backend.HistoryEvent{
		EventId:   100,
		Timestamp: timestamppb.New(time.Now()),
		EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{
				TaskScheduledId:   taskID,
				Result:            wrapperspb.String("world"),
				Attestation:       att,
				SignerCertificate: certChain,
			},
		},
	}

	err = o.VerifyInboxAttestation(t.Context(), st, e)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "verification failed")
	assert.NotNil(t, e.GetTaskCompleted(), "event must not be mutated; caller decides what to do")
	assert.Empty(t, st.ExternalSigningCertificates, "tampered attestation must not absorb signer cert")
}

func TestVerifyInboxAttestation_TamperedChildSignatureReturnsError(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 9
	st := testState(makeChildCreatedEvent(taskID, "child-instance", "in"))

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	att, certChain, err := historysigning.BuildChildAttestation(sgn, historysigning.ChildAttestationInput{
		ParentInstanceId:      o.ActorID,
		ParentTaskScheduledId: taskID,
		Input:                 wrapperspb.String("in"),
		Output:                wrapperspb.String("out"),
		TerminalStatus:        protos.TerminalStatus_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	tamperedPayload := make([]byte, len(att.GetPayload()))
	copy(tamperedPayload, att.GetPayload())
	tamperedPayload[len(tamperedPayload)-1] ^= 0xFF
	att.Payload = tamperedPayload

	e := &backend.HistoryEvent{
		EventId:   200,
		Timestamp: timestamppb.New(time.Now()),
		EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{
			ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{
				TaskScheduledId:   taskID,
				Result:            wrapperspb.String("out"),
				Attestation:       att,
				SignerCertificate: certChain,
			},
		},
	}

	err = o.VerifyInboxAttestation(t.Context(), st, e)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "verification failed")
	assert.NotNil(t, e.GetChildWorkflowInstanceCompleted())
	assert.Empty(t, st.ExternalSigningCertificates)
}

func TestVerifyInboxAttestation_MissingActivityAttestationReturnsError(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 5
	st := testState(makeTaskScheduledEvent(taskID, "noop", ""))

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	e := &backend.HistoryEvent{
		EventId:   300,
		Timestamp: timestamppb.New(time.Now()),
		EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{
				TaskScheduledId: taskID,
			},
		},
	}

	err := o.VerifyInboxAttestation(t.Context(), st, e)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing required attestation")
}

func TestVerifyInboxAttestation_UnknownActivityTaskIDReturnsSentinel(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	// History holds a scheduling event for a DIFFERENT task id, as after a
	// ContinueAsNew history reset or a rolled-back save.
	st := testState(makeTaskScheduledEvent(3, "say", "hello"))

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	att, certChain, err := historysigning.BuildActivityAttestation(sgn, historysigning.ActivityAttestationInput{
		ParentInstanceId:      o.ActorID,
		ParentTaskScheduledId: 7,
		ActivityName:          "say",
		Input:                 wrapperspb.String("hello"),
		Output:                wrapperspb.String("world"),
		TerminalStatus:        protos.ActivityTerminalStatus_ACTIVITY_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	e := &backend.HistoryEvent{
		EventId:   100,
		Timestamp: timestamppb.New(time.Now()),
		EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{
				TaskScheduledId:   7,
				Result:            wrapperspb.String("world"),
				Attestation:       att,
				SignerCertificate: certChain,
			},
		},
	}

	err = o.VerifyInboxAttestation(t.Context(), st, e)
	require.ErrorIs(t, err, ErrUnknownTaskScheduledID)
	assert.Empty(t, st.ExternalSigningCertificates)
}

func TestVerifyInboxAttestation_UnknownChildTaskIDReturnsSentinel(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	st := testState(makeChildCreatedEvent(2, "child-instance", "in"))

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	att, certChain, err := historysigning.BuildChildAttestation(sgn, historysigning.ChildAttestationInput{
		ParentInstanceId:      o.ActorID,
		ParentTaskScheduledId: 9,
		Input:                 wrapperspb.String("in"),
		Output:                wrapperspb.String("out"),
		TerminalStatus:        protos.TerminalStatus_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	e := &backend.HistoryEvent{
		EventId:   200,
		Timestamp: timestamppb.New(time.Now()),
		EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{
			ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{
				TaskScheduledId:   9,
				Result:            wrapperspb.String("out"),
				Attestation:       att,
				SignerCertificate: certChain,
			},
		},
	}

	err = o.VerifyInboxAttestation(t.Context(), st, e)
	require.ErrorIs(t, err, ErrUnknownTaskScheduledID)
	assert.Empty(t, st.ExternalSigningCertificates)
}

func TestVerifyInboxAttestation_StaleChildOnReusedTaskIDReturnsSentinel(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 9
	// Current history records a different invocation at the straggler's task
	// id, as after a ContinueAsNew history reset reused the id.
	st := testState(makeChildCreatedEvent(taskID, "child-new", "new-input"))

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	att, certChain, err := historysigning.BuildChildAttestation(sgn, historysigning.ChildAttestationInput{
		ParentInstanceId:      o.ActorID,
		ParentTaskScheduledId: taskID,
		Input:                 wrapperspb.String("old-input"),
		Output:                wrapperspb.String("out"),
		TerminalStatus:        protos.TerminalStatus_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	e := &backend.HistoryEvent{
		EventId:   200,
		Timestamp: timestamppb.New(time.Now()),
		EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{
			ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{
				TaskScheduledId:   taskID,
				Result:            wrapperspb.String("out"),
				Attestation:       att,
				SignerCertificate: certChain,
			},
		},
	}

	err = o.VerifyInboxAttestation(t.Context(), st, e)
	require.ErrorIs(t, err, ErrUnknownTaskScheduledID,
		"a genuinely attested completion for a superseded invocation must be dropped, not tombstone")
	assert.Empty(t, st.ExternalSigningCertificates)
}

func TestVerifyInboxAttestation_StaleChildTamperedSignatureStillTombstones(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 9
	st := testState(makeChildCreatedEvent(taskID, "child-new", "new-input"))

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	att, certChain, err := historysigning.BuildChildAttestation(sgn, historysigning.ChildAttestationInput{
		ParentInstanceId:      o.ActorID,
		ParentTaskScheduledId: taskID,
		Input:                 wrapperspb.String("old-input"),
		Output:                wrapperspb.String("out"),
		TerminalStatus:        protos.TerminalStatus_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	tamperedSig := make([]byte, len(att.GetSignature()))
	copy(tamperedSig, att.GetSignature())
	tamperedSig[0] ^= 0xFF
	att.Signature = tamperedSig

	e := &backend.HistoryEvent{
		EventId:   200,
		Timestamp: timestamppb.New(time.Now()),
		EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{
			ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{
				TaskScheduledId:   taskID,
				Result:            wrapperspb.String("out"),
				Attestation:       att,
				SignerCertificate: certChain,
			},
		},
	}

	err = o.VerifyInboxAttestation(t.Context(), st, e)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnknownTaskScheduledID,
		"an unverifiable attestation must never be classified as a stale completion")
	assert.Contains(t, err.Error(), "verification failed")
}

func TestVerifyInboxAttestation_StaleChildStatusMismatchStillTombstones(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 9
	st := testState(makeChildCreatedEvent(taskID, "child-instance", "in"))

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	// Genuine attestation for a FAILED outcome delivered inside a Completed
	// event: the enclosing event type contradicts the signed terminal status.
	att, certChain, err := historysigning.BuildChildAttestation(sgn, historysigning.ChildAttestationInput{
		ParentInstanceId:      o.ActorID,
		ParentTaskScheduledId: taskID,
		Input:                 wrapperspb.String("in"),
		TerminalStatus:        protos.TerminalStatus_TERMINAL_STATUS_FAILED,
	})
	require.NoError(t, err)

	e := &backend.HistoryEvent{
		EventId:   200,
		Timestamp: timestamppb.New(time.Now()),
		EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{
			ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{
				TaskScheduledId:   taskID,
				Result:            wrapperspb.String("out"),
				Attestation:       att,
				SignerCertificate: certChain,
			},
		},
	}

	err = o.VerifyInboxAttestation(t.Context(), st, e)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnknownTaskScheduledID,
		"a terminal status contradiction is tampering evidence, not a stale completion")
}

func TestVerifyInboxAttestation_StaleActivityOnReusedTaskIDReturnsSentinel(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 7

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	att, certChain, err := historysigning.BuildActivityAttestation(sgn, historysigning.ActivityAttestationInput{
		ParentInstanceId:      o.ActorID,
		ParentTaskScheduledId: taskID,
		ActivityName:          "say",
		Input:                 wrapperspb.String("old-input"),
		Output:                wrapperspb.String("world"),
		TerminalStatus:        protos.ActivityTerminalStatus_ACTIVITY_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	newEvent := func() *backend.HistoryEvent {
		return &backend.HistoryEvent{
			EventId:   100,
			Timestamp: timestamppb.New(time.Now()),
			EventType: &protos.HistoryEvent_TaskCompleted{
				TaskCompleted: &protos.TaskCompletedEvent{
					TaskScheduledId:   taskID,
					Result:            wrapperspb.String("world"),
					Attestation:       att,
					SignerCertificate: certChain,
				},
			},
		}
	}

	t.Run("same name, different input", func(t *testing.T) {
		st := testState(makeTaskScheduledEvent(taskID, "say", "new-input"))
		err := o.VerifyInboxAttestation(t.Context(), st, newEvent())
		require.ErrorIs(t, err, ErrUnknownTaskScheduledID)
		assert.Empty(t, st.ExternalSigningCertificates)
	})

	t.Run("different activity name", func(t *testing.T) {
		st := testState(makeTaskScheduledEvent(taskID, "compute", "old-input"))
		err := o.VerifyInboxAttestation(t.Context(), st, newEvent())
		require.ErrorIs(t, err, ErrUnknownTaskScheduledID)
		assert.Empty(t, st.ExternalSigningCertificates)
	})
}

func TestVerifyInboxAttestation_StaleActivityTamperedSignatureStillTombstones(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 7
	st := testState(makeTaskScheduledEvent(taskID, "say", "new-input"))

	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	att, certChain, err := historysigning.BuildActivityAttestation(sgn, historysigning.ActivityAttestationInput{
		ParentInstanceId:      o.ActorID,
		ParentTaskScheduledId: taskID,
		ActivityName:          "say",
		Input:                 wrapperspb.String("old-input"),
		Output:                wrapperspb.String("world"),
		TerminalStatus:        protos.ActivityTerminalStatus_ACTIVITY_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	tamperedSig := make([]byte, len(att.GetSignature()))
	copy(tamperedSig, att.GetSignature())
	tamperedSig[0] ^= 0xFF
	att.Signature = tamperedSig

	e := &backend.HistoryEvent{
		EventId:   100,
		Timestamp: timestamppb.New(time.Now()),
		EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{
				TaskScheduledId:   taskID,
				Result:            wrapperspb.String("world"),
				Attestation:       att,
				SignerCertificate: certChain,
			},
		},
	}

	err = o.VerifyInboxAttestation(t.Context(), st, e)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnknownTaskScheduledID)
	assert.Contains(t, err.Error(), "verification failed")
}

// The attestation's algorithm field is not signed, so the stale check must
// compare it with the certificate key type like full verification does.
func TestVerifyInboxAttestation_StaleWithWrongAlgorithmStillTombstones(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)
	o := &Signing{Signer: sgn, ActorID: "parent-instance"}

	const taskID int32 = 9
	const wrongAlg = protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_MLDSA65

	t.Run("child", func(t *testing.T) {
		att, certChain, err := historysigning.BuildChildAttestation(sgn, historysigning.ChildAttestationInput{
			ParentInstanceId:      o.ActorID,
			ParentTaskScheduledId: taskID,
			Input:                 wrapperspb.String("old-input"),
			Output:                wrapperspb.String("out"),
			TerminalStatus:        protos.TerminalStatus_TERMINAL_STATUS_COMPLETED,
		})
		require.NoError(t, err)
		att.Algorithm = wrongAlg

		st := testState(makeChildCreatedEvent(taskID, "child-new", "new-input"))
		err = o.VerifyInboxAttestation(t.Context(), st, &backend.HistoryEvent{
			EventId:   200,
			Timestamp: timestamppb.New(time.Now()),
			EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{
				ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{
					TaskScheduledId:   taskID,
					Result:            wrapperspb.String("out"),
					Attestation:       att,
					SignerCertificate: certChain,
				},
			},
		})
		require.ErrorContains(t, err, "does not match certificate key type")
		require.NotErrorIs(t, err, ErrUnknownTaskScheduledID)
	})

	t.Run("activity", func(t *testing.T) {
		att, certChain, err := historysigning.BuildActivityAttestation(sgn, historysigning.ActivityAttestationInput{
			ParentInstanceId:      o.ActorID,
			ParentTaskScheduledId: taskID,
			ActivityName:          "say",
			Input:                 wrapperspb.String("old-input"),
			Output:                wrapperspb.String("world"),
			TerminalStatus:        protos.ActivityTerminalStatus_ACTIVITY_TERMINAL_STATUS_COMPLETED,
		})
		require.NoError(t, err)
		att.Algorithm = wrongAlg

		st := testState(makeTaskScheduledEvent(taskID, "say", "new-input"))
		err = o.VerifyInboxAttestation(t.Context(), st, &backend.HistoryEvent{
			EventId:   100,
			Timestamp: timestamppb.New(time.Now()),
			EventType: &protos.HistoryEvent_TaskCompleted{
				TaskCompleted: &protos.TaskCompletedEvent{
					TaskScheduledId:   taskID,
					Result:            wrapperspb.String("world"),
					Attestation:       att,
					SignerCertificate: certChain,
				},
			},
		})
		require.ErrorContains(t, err, "does not match certificate key type")
		require.NotErrorIs(t, err, ErrUnknownTaskScheduledID)
	})
}

// The test cert carries spiffe://example.org/ns/default/app-a.
func TestVerifyInboxAttestation_ActivitySignerBoundToDispatchTarget(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 7

	att, certChain, err := historysigning.BuildActivityAttestation(sgn, historysigning.ActivityAttestationInput{
		ParentInstanceId:      "parent-instance",
		ParentTaskScheduledId: taskID,
		ActivityName:          "say",
		Input:                 wrapperspb.String("hello"),
		Output:                wrapperspb.String("world"),
		TerminalStatus:        protos.ActivityTerminalStatus_ACTIVITY_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	newEvent := func() *backend.HistoryEvent {
		return &backend.HistoryEvent{
			EventId:   100,
			Timestamp: timestamppb.New(time.Now()),
			EventType: &protos.HistoryEvent_TaskCompleted{
				TaskCompleted: &protos.TaskCompletedEvent{
					TaskScheduledId:   taskID,
					Result:            wrapperspb.String("world"),
					Attestation:       att,
					SignerCertificate: certChain,
				},
			},
		}
	}

	t.Run("own app dispatch, signed by own app", func(t *testing.T) {
		st := testState(makeTaskScheduledEvent(taskID, "say", "hello"))
		o := &Signing{Signer: sgn, AppID: "app-a", Namespace: "default", ActorID: "parent-instance"}
		e := newEvent()
		require.NoError(t, o.VerifyInboxAttestation(t.Context(), st, e))
		assert.Nil(t, e.GetTaskCompleted().GetSignerCertificate())
		assert.Len(t, st.ExternalSigningCertificates, 1)
	})

	t.Run("own app dispatch, signed by another app", func(t *testing.T) {
		st := testState(makeTaskScheduledEvent(taskID, "say", "hello"))
		o := &Signing{Signer: sgn, AppID: "app-b", Namespace: "default", ActorID: "parent-instance"}
		err := o.VerifyInboxAttestation(t.Context(), st, newEvent())
		require.ErrorIs(t, err, ErrUnknownTaskScheduledID,
			"a genuinely attested completion from the wrong app must be dropped, not tombstone")
		require.ErrorIs(t, err, ErrSignerNotDispatchTarget)
		assert.Contains(t, err.Error(), "not the dispatch target app 'app-b'")
		assert.Empty(t, st.ExternalSigningCertificates)
	})

	// Dispatch never leaves the workflow's namespace, so a namespace named
	// on the router does not change who must sign.
	t.Run("router names another namespace, signed by the target app in own namespace", func(t *testing.T) {
		scheduled := makeTaskScheduledEvent(taskID, "say", "hello")
		scheduled.Router = &protos.TaskRouter{SourceAppID: "app-a", TargetAppID: new("app-a"), TargetAppNamespace: new("other")}
		st := testState(scheduled)
		o := &Signing{Signer: sgn, AppID: "app-a", Namespace: "default", ActorID: "parent-instance"}
		require.NoError(t, o.VerifyInboxAttestation(t.Context(), st, newEvent()))
		assert.Len(t, st.ExternalSigningCertificates, 1)
	})

	t.Run("own app dispatch, signed by same app id in another namespace", func(t *testing.T) {
		st := testState(makeTaskScheduledEvent(taskID, "say", "hello"))
		o := &Signing{Signer: sgn, AppID: "app-a", Namespace: "other", ActorID: "parent-instance"}
		err := o.VerifyInboxAttestation(t.Context(), st, newEvent())
		require.ErrorIs(t, err, ErrUnknownTaskScheduledID)
		assert.Empty(t, st.ExternalSigningCertificates)
	})

	t.Run("remote dispatch, signed by the target app", func(t *testing.T) {
		scheduled := makeTaskScheduledEvent(taskID, "say", "hello")
		scheduled.Router = &protos.TaskRouter{SourceAppID: "app-b", TargetAppID: new("app-a")}
		st := testState(scheduled)
		o := &Signing{Signer: sgn, AppID: "app-b", Namespace: "default", ActorID: "parent-instance"}
		require.NoError(t, o.VerifyInboxAttestation(t.Context(), st, newEvent()))
		assert.Len(t, st.ExternalSigningCertificates, 1)
	})

	t.Run("remote dispatch, signed by the workflow's own app", func(t *testing.T) {
		scheduled := makeTaskScheduledEvent(taskID, "say", "hello")
		scheduled.Router = &protos.TaskRouter{SourceAppID: "app-a", TargetAppID: new("app-c")}
		st := testState(scheduled)
		o := &Signing{Signer: sgn, AppID: "app-a", Namespace: "default", ActorID: "parent-instance"}
		err := o.VerifyInboxAttestation(t.Context(), st, newEvent())
		require.ErrorIs(t, err, ErrUnknownTaskScheduledID)
		assert.Empty(t, st.ExternalSigningCertificates)
	})
}

func TestVerifyInboxAttestation_ChildSignerBoundToDispatchTarget(t *testing.T) {
	t.Parallel()

	certDER, priv := generateTestCert(t)
	sgn := testSignerWithTrust(t, certDER, priv, true)

	const taskID int32 = 9

	att, certChain, err := historysigning.BuildChildAttestation(sgn, historysigning.ChildAttestationInput{
		ParentInstanceId:      "parent-instance",
		ParentTaskScheduledId: taskID,
		Input:                 wrapperspb.String("in"),
		Output:                wrapperspb.String("out"),
		TerminalStatus:        protos.TerminalStatus_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)

	newEvent := func() *backend.HistoryEvent {
		return &backend.HistoryEvent{
			EventId:   200,
			Timestamp: timestamppb.New(time.Now()),
			EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{
				ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{
					TaskScheduledId:   taskID,
					Result:            wrapperspb.String("out"),
					Attestation:       att,
					SignerCertificate: certChain,
				},
			},
		}
	}

	t.Run("own app child, signed by own app", func(t *testing.T) {
		st := testState(makeChildCreatedEvent(taskID, "child", "in"))
		o := &Signing{Signer: sgn, AppID: "app-a", Namespace: "default", ActorID: "parent-instance"}
		require.NoError(t, o.VerifyInboxAttestation(t.Context(), st, newEvent()))
		assert.Len(t, st.ExternalSigningCertificates, 1)
	})

	t.Run("own app child, signed by another app", func(t *testing.T) {
		st := testState(makeChildCreatedEvent(taskID, "child", "in"))
		o := &Signing{Signer: sgn, AppID: "app-b", Namespace: "default", ActorID: "parent-instance"}
		err := o.VerifyInboxAttestation(t.Context(), st, newEvent())
		require.ErrorIs(t, err, ErrUnknownTaskScheduledID)
		assert.Contains(t, err.Error(), "not the dispatch target app 'app-b'")
		assert.Empty(t, st.ExternalSigningCertificates)
	})

	t.Run("router names another namespace, signed by the target app in own namespace", func(t *testing.T) {
		created := makeChildCreatedEvent(taskID, "child", "in")
		created.Router = &protos.TaskRouter{SourceAppID: "app-a", TargetAppID: new("app-a"), TargetAppNamespace: new("other")}
		st := testState(created)
		o := &Signing{Signer: sgn, AppID: "app-a", Namespace: "default", ActorID: "parent-instance"}
		require.NoError(t, o.VerifyInboxAttestation(t.Context(), st, newEvent()))
		assert.Len(t, st.ExternalSigningCertificates, 1)
	})

	t.Run("remote child, signed by the target app", func(t *testing.T) {
		created := makeChildCreatedEvent(taskID, "child", "in")
		created.Router = &protos.TaskRouter{SourceAppID: "app-b", TargetAppID: new("app-a")}
		st := testState(created)
		o := &Signing{Signer: sgn, AppID: "app-b", Namespace: "default", ActorID: "parent-instance"}
		require.NoError(t, o.VerifyInboxAttestation(t.Context(), st, newEvent()))
		assert.Len(t, st.ExternalSigningCertificates, 1)
	})

	t.Run("remote child, signed by the parent's own app", func(t *testing.T) {
		created := makeChildCreatedEvent(taskID, "child", "in")
		created.Router = &protos.TaskRouter{SourceAppID: "app-a", TargetAppID: new("app-c")}
		st := testState(created)
		o := &Signing{Signer: sgn, AppID: "app-a", Namespace: "default", ActorID: "parent-instance"}
		err := o.VerifyInboxAttestation(t.Context(), st, newEvent())
		require.ErrorIs(t, err, ErrUnknownTaskScheduledID)
		assert.Empty(t, st.ExternalSigningCertificates)
	})
}
