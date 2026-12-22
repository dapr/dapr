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

package cert

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rsa"
	cryptotls "crypto/tls"
	"crypto/x509"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// CaptureServingCert dials addr over TLS and returns the leaf certificate
// presented by the server. The handshake itself may fail when the server
// enforces mTLS and the empty client certificate is rejected; the leaf is
// captured before that via VerifyPeerCertificate, which runs on the client as
// soon as the server's certificate is received.
func CaptureServingCert(t *testing.T, ctx context.Context, addr string) *x509.Certificate {
	t.Helper()

	var captured atomic.Pointer[x509.Certificate]
	cfg := &cryptotls.Config{
		//nolint:gosec
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return nil
			}
			cert, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return err
			}
			captured.Store(cert)
			return nil
		},
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		raw, err := dialer.DialContext(dialCtx, "tcp", addr)
		if !assert.NoError(c, err) {
			return
		}
		defer raw.Close()

		tlsConn := cryptotls.Client(raw, cfg)
		_ = tlsConn.HandshakeContext(dialCtx)
		_ = tlsConn.Close()

		assert.NotNil(c, captured.Load(), "no peer certificate captured from %s", addr)
	}, 30*time.Second, 10*time.Millisecond)

	cert := captured.Load()
	require.NotNil(t, cert, "no peer certificate captured from %s", addr)
	return cert
}

// AssertECDSAP384ServingCert asserts that the TLS server at addr presents a
// leaf certificate whose public key is an ECDSA P-384 key, the default
// workload key algorithm.
func AssertECDSAP384ServingCert(t *testing.T, ctx context.Context, addr string) {
	t.Helper()
	cert := CaptureServingCert(t, ctx, addr)
	key, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if assert.True(t, ok, "%s serving cert public key should be *ecdsa.PublicKey, got %T", addr, cert.PublicKey) {
		assert.Equal(t, elliptic.P384(), key.Curve, "%s serving cert curve", addr)
	}
}

// AssertRSAServingCert asserts that the TLS server at addr presents a leaf
// certificate whose public key is an RSA 3072 key.
func AssertRSAServingCert(t *testing.T, ctx context.Context, addr string) {
	t.Helper()
	cert := CaptureServingCert(t, ctx, addr)
	key, ok := cert.PublicKey.(*rsa.PublicKey)
	if assert.True(t, ok, "%s serving cert public key should be *rsa.PublicKey, got %T", addr, cert.PublicKey) {
		assert.Equal(t, 3072, key.N.BitLen(), "%s serving cert key size", addr)
	}
}

// IsECDSAKey returns a predicate which reports whether a public key is an
// ECDSA key on the given curve.
func IsECDSAKey(curve elliptic.Curve) func(crypto.PublicKey) bool {
	return func(pub crypto.PublicKey) bool {
		key, ok := pub.(*ecdsa.PublicKey)
		return ok && key.Curve == curve
	}
}

// IsMLDSAKey returns a predicate which reports whether a public key is an
// ML-DSA key of the given parameter set.
func IsMLDSAKey(params mldsa.Parameters) func(crypto.PublicKey) bool {
	return func(pub crypto.PublicKey) bool {
		key, ok := pub.(*mldsa.PublicKey)
		return ok && key.Parameters() == params
	}
}
