/*
Copyright 2023 The Dapr Authors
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

package spiffe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/peer"
)

func TestFromStrings(t *testing.T) {
	tests := map[string]struct {
		td     spiffeid.TrustDomain
		appID  string
		ns     string
		expErr error
		expID  *Parsed
	}{
		"valid SPIFFE ID": {
			td:    spiffeid.RequireTrustDomainFromString("example.org"),
			ns:    "test",
			appID: "app",
			expID: &Parsed{
				id:        spiffeid.RequireFromString("spiffe://example.org/ns/test/app"),
				namespace: "test",
				appID:     "app",
			},
		},
		"SPIFFE ID: no namespace": {
			td:     spiffeid.RequireTrustDomainFromString("example.org"),
			ns:     "",
			appID:  "app",
			expErr: errors.New("malformed SPIFFE ID"),
			expID:  nil,
		},
		"SPIFFE ID: no app ID": {
			td:     spiffeid.RequireTrustDomainFromString("example.org"),
			ns:     "test",
			appID:  "",
			expErr: errors.New("malformed SPIFFE ID"),
			expID:  nil,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			id, err := FromStrings(test.td, test.ns, test.appID)
			assert.Equal(t, test.expErr, err)
			assert.Equal(t, test.expID, id)
		})
	}
}

func TestFromID(t *testing.T) {
	tests := map[string]struct {
		id     string
		expErr bool
		expNS  string
		expApp string
	}{
		"valid":          {id: "spiffe://example.org/ns/my-ns/my-app", expNS: "my-ns", expApp: "my-app"},
		"extra segments": {id: "spiffe://example.org/ns/my-ns/my-app/extra", expNS: "my-ns", expApp: "my-app"},
		"missing app":    {id: "spiffe://example.org/ns/my-ns", expErr: true},
		"wrong prefix":   {id: "spiffe://example.org/foo/my-ns/my-app", expErr: true},
		"no path":        {id: "spiffe://example.org", expErr: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			parsed, err := FromID(spiffeid.RequireFromString(test.id))
			if test.expErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.expNS, parsed.Namespace())
			assert.Equal(t, test.expApp, parsed.AppID())
			assert.Equal(t, "example.org", parsed.TrustDomain().String())
		})
	}
}

func TestFromGRPCContext(t *testing.T) {
	withAuth := func(auth credentials.AuthInfo) context.Context {
		return peer.NewContext(t.Context(), &peer.Peer{AuthInfo: auth})
	}
	// grpc leaves TLSInfo.SPIFFEID nil for IDs it considers invalid, such as a
	// trust domain longer than 255 bytes, which go-spiffe still verifies.
	withCert := func(uris ...string) context.Context {
		cert := new(x509.Certificate)
		for _, u := range uris {
			parsed, err := url.Parse(u)
			require.NoError(t, err)
			cert.URIs = append(cert.URIs, parsed)
		}
		return withAuth(credentials.TLSInfo{State: tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}})
	}
	longTD := strings.Repeat("a", 300) + ".com"
	_, insecureInfo, err := insecure.NewCredentials().ServerHandshake(nil)
	require.NoError(t, err)

	t.Run("no TLS peer is not an identity", func(t *testing.T) {
		for name, ctx := range map[string]context.Context{
			"no peer":      t.Context(),
			"no auth info": withAuth(nil),
			"no peer cert": withAuth(credentials.TLSInfo{}),
			"insecure":     withAuth(insecureInfo),
		} {
			id, ok, err := FromGRPCContext(ctx)
			require.NoError(t, err, name)
			assert.False(t, ok, name)
			assert.Nil(t, id, name)
		}
	})

	t.Run("identity is read from the peer certificate", func(t *testing.T) {
		for _, td := range []string{"example.org", longTD} {
			parsed, ok, err := FromGRPCContext(withCert("spiffe://" + td + "/ns/my-ns/my-app"))
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, td, parsed.TrustDomain().Name())
			assert.Equal(t, "my-ns", parsed.Namespace())
			assert.Equal(t, "my-app", parsed.AppID())
		}
	})

	t.Run("a peer certificate without a usable identity is an error", func(t *testing.T) {
		for name, ctx := range map[string]context.Context{
			"no URI SAN":    withCert(),
			"two URI SANs":  withCert("spiffe://example.org/ns/a/b", "spiffe://example.org/ns/c/d"),
			"not SPIFFE":    withCert("https://example.org/ns/my-ns/my-app"),
			"not a Dapr ID": withCert("spiffe://example.org/foo"),
		} {
			id, ok, err := FromGRPCContext(ctx)
			require.Error(t, err, name)
			assert.False(t, ok, name)
			assert.Nil(t, id, name)
		}
	})
}
