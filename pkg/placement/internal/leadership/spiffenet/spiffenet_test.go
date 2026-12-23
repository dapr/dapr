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

package spiffenet

import (
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/kit/crypto/test"
)

func TestAccept(t *testing.T) {
	pki := test.GenPKI(t, test.PKIOptions{LeafDNS: "server.local", ClientDNS: "client.local"})
	pool := x509.NewCertPool()
	pool.AddCert(pki.RootCert)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	stream := New(t.Context(), Options{
		Listener: tls.NewListener(lis, &tls.Config{
			Certificates: []tls.Certificate{{Certificate: [][]byte{pki.LeafCert.Raw}, PrivateKey: pki.LeafPK}},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    pool,
			MinVersion:   tls.VersionTLS12,
		}),
	})
	t.Cleanup(func() { stream.Close() })

	accepted := make(chan net.Conn, 1)
	go func() {
		for {
			conn, aerr := stream.Accept()
			if aerr != nil {
				return
			}
			accepted <- conn
		}
	}()

	// A peer which never starts the handshake must not be handed to raft, nor
	// hold up the peers behind it.
	idle, err := net.Dial("tcp", lis.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { idle.Close() })

	// A peer without a client certificate must be rejected. With TLS 1.3 the
	// client only learns of the rejection on its first read.
	noCert, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", lis.Addr().String(), &tls.Config{
		RootCAs:    pool,
		ServerName: "server.local",
		MinVersion: tls.VersionTLS12,
	})
	require.NoError(t, err)
	t.Cleanup(func() { noCert.Close() })
	_, err = noCert.Read(make([]byte, 1))
	require.Error(t, err)

	select {
	case conn := <-accepted:
		require.Fail(t, "unexpected connection accepted", conn.RemoteAddr())
	case <-time.After(time.Second):
	}

	// A peer which completes the mTLS handshake is handed to raft.
	client, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", lis.Addr().String(), &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{pki.ClientCert.Raw}, PrivateKey: pki.ClientPK}},
		RootCAs:      pool,
		ServerName:   "server.local",
		MinVersion:   tls.VersionTLS12,
	})
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	select {
	case conn := <-accepted:
		t.Cleanup(func() { conn.Close() })
		assert.Equal(t, client.LocalAddr().String(), conn.RemoteAddr().String())
		tconn, ok := conn.(*tls.Conn)
		require.True(t, ok)
		assert.True(t, tconn.ConnectionState().HandshakeComplete)
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for the handshaken connection to be accepted")
	}

	require.NoError(t, stream.Close())
	_, err = stream.Accept()
	require.ErrorIs(t, err, net.ErrClosed)
}
