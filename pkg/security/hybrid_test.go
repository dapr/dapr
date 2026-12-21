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

package security

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/healthz"
)

type syncBuffer struct {
	lock sync.Mutex
	buf  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.buf.Write(p)
}

// take returns and clears what has been written so far.
func (s *syncBuffer) take() string {
	s.lock.Lock()
	defer s.lock.Unlock()
	defer s.buf.Reset()
	return s.buf.String()
}

func newTestRoot(t *testing.T) (*x509.Certificate, ed25519.PrivateKey) {
	t.Helper()

	_, rootKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, rootKey.Public(), rootKey)
	require.NoError(t, err)
	root, err := x509.ParseCertificate(rootDER)
	require.NoError(t, err)
	return root, rootKey
}

func Test_hybridOnly(t *testing.T) {
	id := spiffeid.RequireFromString("spiffe://test.example.com/ns/foo/bar")
	sec, _, _ := newTestSecurity(t, id)
	ctx := t.Context()

	hybrid := []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}
	classical := map[string]func(*tls.Config){
		"classical groups": func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256} },
		"TLS 1.2":          func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12 },
	}

	logs := new(syncBuffer)
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stdout) })
	const refused = "Refusing TLS handshake from 127.0.0.1"
	// Every refusal below is expected to be logged.
	interval := refusedHelloLogInterval
	refusedHelloLogInterval = 0
	t.Cleanup(func() { refusedHelloLogInterval = interval })

	clientCfg := sec.MTLSClientConfig(id)
	assert.Equal(t, uint16(tls.VersionTLS13), clientCfg.MinVersion)
	assert.Equal(t, hybrid, clientCfg.CurvePreferences)

	// serve accepts one connection and reports the server side handshake error.
	serve := func(t *testing.T, lis net.Listener) <-chan error {
		errCh := make(chan error, 1)
		go func() {
			conn, aerr := lis.Accept()
			if aerr != nil {
				errCh <- aerr
				return
			}
			defer conn.Close()
			errCh <- conn.(*tls.Conn).HandshakeContext(ctx)
		}()
		t.Cleanup(func() { lis.Close() })
		return errCh
	}
	listen := func(t *testing.T) net.Listener {
		lis, lerr := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, lerr)
		return lis
	}

	t.Run("listener and dialer negotiate a hybrid group over TLS 1.3", func(t *testing.T) {
		lis := sec.NetListenerID(listen(t), id)
		errCh := serve(t, lis)
		conn, err := sec.NetDialerID(ctx, id, time.Second*5)("tcp", lis.Addr().String())
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, <-errCh)
		state := conn.(*tls.Conn).ConnectionState()
		assert.Equal(t, uint16(tls.VersionTLS13), state.Version)
		assert.Equal(t, tls.X25519MLKEM768, state.CurveID)
		assert.NotContains(t, logs.take(), refused)
	})

	for name, weaken := range classical {
		t.Run("listener refuses a client offering only "+name, func(t *testing.T) {
			lis := sec.NetListenerID(listen(t), id)
			errCh := serve(t, lis)
			cfg := clientCfg.Clone()
			weaken(cfg)
			_, err := tls.Dial("tcp", lis.Addr().String(), cfg)
			require.Error(t, err)
			require.Error(t, <-errCh)
			assert.Contains(t, logs.take(), refused)
		})

		t.Run("dialer refuses a server offering only "+name, func(t *testing.T) {
			// A server certificate which the dialer would otherwise accept.
			cfg := &tls.Config{
				MinVersion: tls.VersionTLS12,
				GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
					return clientCfg.GetClientCertificate(new(tls.CertificateRequestInfo))
				},
			}
			weaken(cfg)
			lis := tls.NewListener(listen(t), cfg)
			errCh := serve(t, lis)
			_, err := sec.NetDialerID(ctx, id, time.Second*5)("tcp", lis.Addr().String())
			require.Error(t, err)
			require.Error(t, <-errCh)
		})
	}

	t.Run("dialer accepts the same server once it offers a hybrid group", func(t *testing.T) {
		lis := tls.NewListener(listen(t), &tls.Config{
			MinVersion: tls.VersionTLS13,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return clientCfg.GetClientCertificate(new(tls.CertificateRequestInfo))
			},
		})
		errCh := serve(t, lis)
		conn, err := sec.NetDialerID(ctx, id, time.Second*5)("tcp", lis.Addr().String())
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		require.NoError(t, <-errCh)
	})
}

// The refusal is logged before the peer is authenticated: a peer must not be
// able to flood the log, or to fill it with the ~32,000 groups a ClientHello
// can carry.
func Test_hybridOnly_refusalWarningIsLimited(t *testing.T) {
	logs := new(syncBuffer)
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stdout) })
	lastRefusedHelloLog.Store(0)

	conn, peer := net.Pipe()
	t.Cleanup(func() {
		conn.Close()
		peer.Close()
	})
	hello := &tls.ClientHelloInfo{
		Conn:              conn,
		SupportedVersions: []uint16{tls.VersionTLS13},
		SupportedCurves:   make([]tls.CurveID, 32000),
	}
	cfg := hybridOnly(new(tls.Config))
	for range 100 {
		_, err := cfg.GetConfigForClient(hello)
		require.NoError(t, err)
	}

	out := logs.take()
	assert.Equal(t, 1, strings.Count(out, "Refusing TLS handshake"))
	assert.Contains(t, out, "and 31984 more")
	assert.Less(t, len(out), 1024)
}

// Without a usable hybrid group, New must fail instead of every connection
// failing later. Go 1.27 ignores GODEBUG=tlsmlkem=0 when CurvePreferences is
// set, so the test swaps in a group ID Go does not support.
func TestNew_HybridKeyExchangeUnavailable(t *testing.T) {
	root, _ := newTestRoot(t)
	opts := Options{
		TrustAnchors:            pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}),
		AppID:                   "bar",
		ControlPlaneTrustDomain: "test.example.com",
		ControlPlaneNamespace:   "default",
		MTLSEnabled:             true,
		Healthz:                 healthz.New(),
	}

	_, err := New(t.Context(), opts)
	require.NoError(t, err)

	orig := hybridGroups
	hybridGroups = []tls.CurveID{0xfefe}
	t.Cleanup(func() { hybridGroups = orig })
	_, err = New(t.Context(), opts)
	require.ErrorContains(t, err, "post-quantum hybrid key exchange")
}
