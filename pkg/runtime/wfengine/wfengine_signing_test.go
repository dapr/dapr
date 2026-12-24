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

package wfengine

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/x509"
	"testing"

	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	"github.com/stretchr/testify/require"

	"github.com/dapr/kit/crypto/spiffe/signer"
)

type staticSVID x509svid.SVID

func (s *staticSVID) GetX509SVID() (*x509svid.SVID, error) {
	return (*x509svid.SVID)(s), nil
}

// History signing does not support ML-DSA-44 keys: the engine must refuse to
// start rather than fail on the first workflow.
func TestNewHistorySigningUnsupportedKey(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA44())
	require.NoError(t, err)

	_, err = New(Options{
		WorkflowHistorySigning: true,
		Signer: signer.New(&staticSVID{
			Certificates: []*x509.Certificate{{Raw: []byte("cert")}},
			PrivateKey:   key,
		}, nil),
	})
	require.ErrorContains(t, err, "cannot sign workflow history")
	require.ErrorContains(t, err, "unsupported ML-DSA parameter set: ML-DSA-44")
}

// The probe must go through history signing, not only the key: here the key
// signs but its certificate cannot be read, so no history signature could
// record an algorithm.
func TestNewHistorySigningUnreadableCertificate(t *testing.T) {
	_, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)

	_, err = New(Options{
		WorkflowHistorySigning: true,
		Signer: signer.New(&staticSVID{
			Certificates: []*x509.Certificate{{Raw: []byte("cert")}},
			PrivateKey:   key,
		}, nil),
	})
	require.ErrorContains(t, err, "cannot sign workflow history")
	require.ErrorContains(t, err, "failed to parse certificate")
}
