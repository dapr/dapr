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
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	cryptotls "crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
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

// SelfSignedSVID returns an X.509 SVID for id that is not signed by any CA.
func SelfSignedSVID(t *testing.T, id spiffeid.ID) *x509svid.SVID {
	t.Helper()
	return IssuedSVID(t, id, nil, nil)
}

// IssuedSVID returns an X.509 SVID for id, signed by the first certificate of
// issChain with issKey, for any SPIFFE ID, including IDs Sentry would not
// issue. The SVID is self-signed when issChain is empty.
func IssuedSVID(t *testing.T, id spiffeid.ID, issChain []*x509.Certificate, issKey any) *x509svid.SVID {
	t.Helper()

	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		URIs:         []*url.URL{id.URL()},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	parent, parentKey := tmpl, any(key)
	if len(issChain) > 0 {
		parent, parentKey = issChain[0], issKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, key.Public(), parentKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return &x509svid.SVID{ID: id, Certificates: append([]*x509.Certificate{cert}, issChain...), PrivateKey: key}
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
