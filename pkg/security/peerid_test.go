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
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/peer"

	"github.com/dapr/dapr/pkg/healthz"
	daprspiffe "github.com/dapr/dapr/pkg/security/spiffe"
	"github.com/dapr/kit/crypto/spiffe"
)

// A trust domain longer than 255 bytes passes go-spiffe verification, but grpc
// leaves credentials.TLSInfo.SPIFFEID nil for it. The server must not crash,
// and the caller must still be identified, not treated as a connection
// without mTLS.
func TestGRPCServerOptionMTLS_LongTrustDomain(t *testing.T) {
	sec, root, rootKey := newTestSecurity(t, spiffeid.RequireFromString("spiffe://test.example.com/ns/foo/bar"))

	longTD := strings.Repeat("a", 300) + ".com"
	clientID := spiffeid.RequireFromString("spiffe://" + longTD + "/ns/default/long-app")
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	leaf, err := signLeaf(root, rootKey, pub, clientID.URL())
	require.NoError(t, err)

	type result struct {
		id       *daprspiffe.Parsed
		ok       bool
		err      error
		grpcSPID bool
	}
	resCh := make(chan result, 1)
	srv := grpc.NewServer(sec.GRPCServerOptionMTLS(),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			var r result
			r.id, r.ok, r.err = daprspiffe.FromGRPCContext(ctx)
			if p, ok := peer.FromContext(ctx); ok {
				if info, ok := p.AuthInfo.(credentials.TLSInfo); ok {
					r.grpcSPID = info.SPIFFEID != nil
				}
			}
			resCh <- r
			return handler(ctx, req)
		}),
	)
	healthpb.RegisterHealthServer(srv, health.NewServer())
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, //nolint:gosec
		Certificates:       []tls.Certificate{{Certificate: [][]byte{leaf.Raw}, PrivateKey: key}},
	})))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	_, err = healthpb.NewHealthClient(conn).Check(t.Context(), new(healthpb.HealthCheckRequest))
	require.NoError(t, err)

	r := <-resCh
	assert.False(t, r.grpcSPID, "grpc is expected to drop the over-long SPIFFE ID")
	require.NoError(t, r.err)
	require.True(t, r.ok, "a verified peer must never look like a connection without mTLS")
	assert.Equal(t, longTD, r.id.TrustDomain().Name())
	assert.Equal(t, "long-app", r.id.AppID())
}

// newTestSecurity returns a running mTLS security handler serving the given
// ID, and the root CA which signed it.
func newTestSecurity(t *testing.T, id spiffeid.ID) (Handler, *x509.Certificate, ed25519.PrivateKey) {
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

	p, err := New(t.Context(), Options{
		TrustAnchors:            pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}),
		AppID:                   "bar",
		ControlPlaneTrustDomain: id.TrustDomain().Name(),
		ControlPlaneNamespace:   "dapr-system",
		MTLSEnabled:             true,
		OverrideCertRequestFn: func(_ context.Context, csrDER []byte) (*spiffe.SVIDResponse, error) {
			csr, cerr := x509.ParseCertificateRequest(csrDER)
			if cerr != nil {
				return nil, cerr
			}
			cert, cerr := signLeaf(root, rootKey, csr.PublicKey, id.URL())
			return &spiffe.SVIDResponse{X509Certificates: []*x509.Certificate{cert}}, cerr
		},
		Healthz: healthz.New(),
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		assert.NoError(t, p.Run(ctx))
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	sec, err := p.Handler(ctx)
	require.NoError(t, err)
	return sec, root, rootKey
}

func signLeaf(root *x509.Certificate, rootKey ed25519.PrivateKey, pub any, uri *url.URL) (*x509.Certificate, error) {
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		URIs:         []*url.URL{uri},
	}, root, pub, rootKey)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}
