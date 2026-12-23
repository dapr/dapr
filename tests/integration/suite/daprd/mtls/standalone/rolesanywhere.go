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
	nethttp "net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/cert"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(rolesanywhere))
}

// rolesAnywhereComponent authenticates with AWS IAM Roles Anywhere, which
// signs requests with the workload's X.509 SVID key and only accepts ECDSA
// keys. For other keys the key check fails before any request is built. For
// ECDSA keys the signed request goes to rolesAnywhereHost, which the test
// routes to a local proxy so nothing reaches AWS.
const rolesAnywhereComponent = `
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: s3
spec:
  type: bindings.aws.s3
  version: v1
  ignoreErrors: true
  metadata:
  - name: bucket
    value: dapr-test
  - name: region
    value: us-east-1
  - name: trustAnchorArn
    value: arn:aws:rolesanywhere:us-east-1:123456789012:trust-anchor/00000000-0000-0000-0000-000000000000
  - name: trustProfileArn
    value: arn:aws:rolesanywhere:us-east-1:123456789012:profile/00000000-0000-0000-0000-000000000000
  - name: assumeRoleArn
    value: arn:aws:iam::123456789012:role/dapr
`

const rolesAnywhereHost = "rolesanywhere.us-east-1.amazonaws.com:443"

// x509KeyTypeKey mirrors SpiffeProbeX509KeyTypeKey in
// cmd/daprd/components/state_spiffeprobe.go, which is behind a build tag.
const x509KeyTypeKey = "x509-key-type"

// rolesanywhere tests the workload key algorithm IAM Roles Anywhere needs.
type rolesanywhere struct {
	sentry    *sentry.Sentry
	placement *placement.Placement
	scheduler *scheduler.Scheduler

	defaultDaprd *daprd.Daprd
	defaultLog   *logline.LogLine
	ed25519Daprd *daprd.Daprd
	ed25519Log   *logline.LogLine
	ecdsaDaprd   *daprd.Daprd

	// proxy records CONNECTs to rolesAnywhereHost and answers the tunnel with
	// an untrusted certificate. Certificate errors are not retried, so the
	// component init fails at once instead of retrying for minutes.
	proxy        *prochttp.HTTP
	proxyConnect atomic.Bool
}

func (r *rolesanywhere) Setup(t *testing.T) []framework.Option {
	r.sentry = sentry.New(t)
	bundle := r.sentry.CABundle()

	taFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(taFile, bundle.X509.TrustAnchors, 0o600))

	r.scheduler = scheduler.New(t,
		scheduler.WithSentry(r.sentry),
		scheduler.WithID("dapr-scheduler-server-0"),
	)
	r.placement = placement.New(t,
		placement.WithEnableTLS(true),
		placement.WithTrustAnchorsFile(taFile),
		placement.WithSentryAddress(r.sentry.Address()),
	)

	r.ed25519Log = logline.New(t, logline.WithStdoutLineContains(
		"workload private key is ed25519.PrivateKey, but IAM Roles Anywhere requires ECDSA",
	))

	r.ed25519Daprd = daprd.New(t,
		daprd.WithAppID("roles-anywhere-ed25519"),
		daprd.WithMode("standalone"),
		daprd.WithExecOptions(
			exec.WithEnvVars(t, "DAPR_TRUST_ANCHORS", string(bundle.X509.TrustAnchors)),
			exec.WithStdout(r.ed25519Log.Stdout()),
		),
		daprd.WithSentryAddress(r.sentry.Address()),
		daprd.WithPlacementAddresses(r.placement.Address()),
		daprd.WithSchedulerAddresses(r.scheduler.Address()),
		daprd.WithEnableMTLS(true),
		daprd.WithWorkloadKeyAlgorithm("ed25519"),
		daprd.WithResourceFiles(rolesAnywhereComponent, spiffeProbeComponent),
	)

	untrusted := cert.SelfSignedSVID(t, spiffeid.RequireFromString("spiffe://example.com/untrusted"))
	r.proxy = prochttp.New(t, prochttp.WithHandler(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, req *nethttp.Request) {
		if req.Method != nethttp.MethodConnect {
			w.WriteHeader(nethttp.StatusForbidden)
			return
		}
		if req.Host == rolesAnywhereHost {
			r.proxyConnect.Store(true)
		}
		conn, _, err := nethttp.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
			return
		}
		_ = tls.Server(conn, &tls.Config{
			MinVersion: tls.VersionTLS12,
			Certificates: []tls.Certificate{{
				Certificate: [][]byte{untrusted.Certificates[0].Raw},
				PrivateKey:  untrusted.PrivateKey,
			}},
		}).Handshake()
	})))

	// The component init fails because the proxy's certificate is not
	// trusted. The failure, logged on this line, must not be the key check.
	r.defaultLog = logline.New(t, logline.WithStdoutLineContains("Failed to init component s3"))

	r.defaultDaprd = daprd.New(t,
		daprd.WithAppID("roles-anywhere-default"),
		daprd.WithMode("standalone"),
		daprd.WithExecOptions(
			exec.WithEnvVars(t,
				"DAPR_TRUST_ANCHORS", string(bundle.X509.TrustAnchors),
				"HTTPS_PROXY", "http://127.0.0.1:"+strconv.Itoa(r.proxy.Port()),
			),
			exec.WithStdout(r.defaultLog.Stdout()),
		),
		daprd.WithSentryAddress(r.sentry.Address()),
		daprd.WithPlacementAddresses(r.placement.Address()),
		daprd.WithSchedulerAddresses(r.scheduler.Address()),
		daprd.WithEnableMTLS(true),
		daprd.WithResourceFiles(rolesAnywhereComponent, spiffeProbeComponent),
	)

	r.ecdsaDaprd = daprd.New(t,
		daprd.WithAppID("roles-anywhere-ecdsa"),
		daprd.WithMode("standalone"),
		daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_TRUST_ANCHORS", string(bundle.X509.TrustAnchors))),
		daprd.WithSentryAddress(r.sentry.Address()),
		daprd.WithPlacementAddresses(r.placement.Address()),
		daprd.WithSchedulerAddresses(r.scheduler.Address()),
		daprd.WithEnableMTLS(true),
		daprd.WithWorkloadKeyAlgorithm("ecdsa"),
		daprd.WithResourceFiles(spiffeProbeComponent),
	)

	return []framework.Option{
		framework.WithProcesses(r.ed25519Log, r.defaultLog, r.proxy, r.sentry, r.placement, r.scheduler, r.ed25519Daprd, r.defaultDaprd, r.ecdsaDaprd),
	}
}

func (r *rolesanywhere) Run(t *testing.T, ctx context.Context) {
	r.sentry.WaitUntilRunning(t, ctx)
	r.placement.WaitUntilRunning(t, ctx)
	r.scheduler.WaitUntilRunning(t, ctx)
	r.ed25519Daprd.WaitUntilRunning(t, ctx)
	r.defaultDaprd.WaitUntilRunning(t, ctx)
	r.ecdsaDaprd.WaitUntilRunning(t, ctx)

	keyType := func(t *testing.T, d *daprd.Daprd) string {
		t.Helper()
		resp, err := d.GRPCClient(t, ctx).GetState(ctx, &rtv1.GetStateRequest{
			StoreName: "spiffeprobe-store",
			Key:       x509KeyTypeKey,
		})
		require.NoError(t, err)
		return string(resp.GetData())
	}

	t.Run("an Ed25519 workload key is rejected by IAM Roles Anywhere", func(t *testing.T) {
		assert.Equal(t, "ed25519.PrivateKey", keyType(t, r.ed25519Daprd))
		r.ed25519Log.EventuallyFoundAll(t)
	})

	t.Run("the default ECDSA P-384 workload key passes the IAM Roles Anywhere key check", func(t *testing.T) {
		assert.Equal(t, "*ecdsa.PrivateKey P-384", keyType(t, r.defaultDaprd))
		r.defaultLog.EventuallyFoundAll(t)
		assert.False(t, r.defaultLog.Contains("requires ECDSA"), "the P-384 key was rejected")
		assert.True(t, r.defaultLog.Contains("failed to retrieve credentials"), "the component did not get as far as sending the request")
		// The request is only sent after it has been signed with the key.
		assert.Eventually(t, r.proxyConnect.Load, time.Second*10, time.Millisecond*10,
			"no signed request was sent to %s", rolesAnywhereHost)
	})

	t.Run("--workload-key-algorithm=ecdsa gives the workload an ECDSA P-256 key", func(t *testing.T) {
		assert.Equal(t, "*ecdsa.PrivateKey P-256", keyType(t, r.ecdsaDaprd))
	})
}
