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

package standalone

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(hybrid))
}

// hybrid tests that Dapr to Dapr mTLS only negotiates TLS 1.3 with a
// post-quantum hybrid key exchange.
type hybrid struct {
	daprd     *daprd.Daprd
	classic   *daprd.Daprd
	sentry    *sentry.Sentry
	placement *placement.Placement
	scheduler *scheduler.Scheduler

	fakePlacement net.Listener
	helloCh       chan *tls.ClientHelloInfo
}

func (h *hybrid) Setup(t *testing.T) []framework.Option {
	h.sentry = sentry.New(t)

	bundle := h.sentry.CABundle()

	taFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(taFile, bundle.X509.TrustAnchors, 0o600))

	h.scheduler = scheduler.New(t,
		scheduler.WithSentry(h.sentry),
		scheduler.WithID("dapr-scheduler-server-0"),
	)

	h.placement = placement.New(t,
		placement.WithEnableTLS(true),
		placement.WithTrustAnchorsFile(taFile),
		placement.WithSentryAddress(h.sentry.Address()),
	)

	h.daprd = daprd.New(t,
		daprd.WithAppID("my-app"),
		daprd.WithMode("standalone"),
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_TRUST_ANCHORS", string(bundle.X509.TrustAnchors))),
		daprd.WithSentryAddress(h.sentry.Address()),
		daprd.WithPlacementAddresses(h.placement.Address()),
		daprd.WithSchedulerAddresses(h.scheduler.Address()),
		daprd.WithEnableMTLS(true),
	)

	// A server posing as placement which only supports classical key exchange.
	// The certificate is never reached, as the handshake fails on the hello.
	var err error
	h.fakePlacement, err = net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { h.fakePlacement.Close() })
	h.helloCh = make(chan *tls.ClientHelloInfo, 1)

	h.classic = daprd.New(t,
		daprd.WithAppID("my-classic-app"),
		daprd.WithMode("standalone"),
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_TRUST_ANCHORS", string(bundle.X509.TrustAnchors))),
		daprd.WithSentryAddress(h.sentry.Address()),
		daprd.WithPlacementAddresses(h.fakePlacement.Addr().String()),
		daprd.WithSchedulerAddresses(h.scheduler.Address()),
		daprd.WithInMemoryActorStateStore("mystore"),
		daprd.WithEnableMTLS(true),
	)

	return []framework.Option{
		framework.WithProcesses(h.sentry, h.placement, h.scheduler, h.daprd, h.classic),
	}
}

func (h *hybrid) Run(t *testing.T, ctx context.Context) {
	h.sentry.WaitUntilRunning(t, ctx)
	h.placement.WaitUntilRunning(t, ctx)
	h.scheduler.WaitUntilRunning(t, ctx)
	h.daprd.WaitUntilRunning(t, ctx)

	svid := h.sentry.SignSVID(t, ctx, "spiffe://localhost/ns/default/dapr-sentry", "default", "another-app")

	targets := map[string]struct {
		port int
		id   string
	}{
		"daprd":     {h.daprd.InternalGRPCPort(), "spiffe://public/ns/default/my-app"},
		"sentry":    {h.sentry.Port(), "spiffe://localhost/ns/default/dapr-sentry"},
		"placement": {h.placement.Port(), "spiffe://localhost/ns/default/dapr-placement"},
		"scheduler": {h.scheduler.Port(), "spiffe://localhost/ns/default/dapr-scheduler"},
	}

	for name, target := range targets {
		t.Run(name, func(t *testing.T) {
			id := spiffeid.RequireFromString(target.id)
			bundle, err := x509bundle.Parse(id.TrustDomain(), h.sentry.CABundle().X509.TrustAnchors)
			require.NoError(t, err)

			dial := func(fn func(*tls.Config)) (net.Conn, error) {
				cfg := tlsconfig.MTLSClientConfig(svid, bundle, tlsconfig.AuthorizeID(id))
				cfg.NextProtos = []string{"h2"}
				fn(cfg)
				return (&tls.Dialer{Config: cfg}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(target.port)))
			}

			conn, err := dial(func(*tls.Config) {})
			require.NoError(t, err)
			state := conn.(*tls.Conn).ConnectionState()
			require.NoError(t, conn.Close())
			assert.Equal(t, uint16(tls.VersionTLS13), state.Version)
			assert.Equal(t, tls.X25519MLKEM768, state.CurveID)

			_, err = dial(func(cfg *tls.Config) {
				cfg.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256}
			})
			require.Error(t, err, "classical only key exchange must be refused")

			_, err = dial(func(cfg *tls.Config) {
				cfg.MaxVersion = tls.VersionTLS12
			})
			require.Error(t, err, "TLS 1.2 must be refused")
		})
	}

	t.Run("daprd refuses a classical only placement", func(t *testing.T) {
		lis := tls.NewListener(h.fakePlacement, &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				select {
				case h.helloCh <- hello:
				default:
				}
				return &tls.Config{
					MinVersion:       tls.VersionTLS12,
					CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256},
					GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
						return &tls.Certificate{
							Certificate: [][]byte{svid.Certificates[0].Raw},
							PrivateKey:  svid.PrivateKey,
						}, nil
					},
				}, nil
			},
		})

		errCh := make(chan error, 1)
		go func() {
			conn, err := lis.Accept()
			if err != nil {
				errCh <- err
				return
			}
			defer conn.Close()
			errCh <- conn.(*tls.Conn).HandshakeContext(ctx)
		}()

		select {
		case err := <-errCh:
			require.ErrorContains(t, err, "no key exchanges supported by both client and server")
		case <-time.After(time.Second * 20):
			require.Fail(t, "timed out waiting for daprd to dial placement")
		}

		hello := <-h.helloCh
		assert.Equal(t, []uint16{tls.VersionTLS13}, hello.SupportedVersions)
		assert.Equal(t,
			[]tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024},
			hello.SupportedCurves,
		)
	})
}
