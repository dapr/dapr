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

package sentry

import (
	"context"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	nethttp "net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/cert"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	procsentry "github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
	cryptopem "github.com/dapr/kit/crypto/pem"
)

func init() {
	suite.Register(new(defaults))
}

// defaults tests the key algorithms used when nothing is configured: on a
// fresh install, and on an install which already has an Ed25519 CA.
type defaults struct {
	fresh  *procsentry.Sentry
	stored *procsentry.Sentry
	app    *app.App
}

func (d *defaults) Setup(t *testing.T) []framework.Option {
	d.fresh = procsentry.New(t,
		procsentry.WithWriteTrustBundle(false),
		procsentry.WithEnableJWT(true),
	)
	// The framework's pre-made CA has Ed25519 root and issuer keys.
	d.stored = procsentry.New(t)
	d.app = app.New(t, app.WithHandlerFunc("/hello", func(nethttp.ResponseWriter, *nethttp.Request) {}))

	return []framework.Option{framework.WithProcesses(d.fresh, d.stored, d.app)}
}

func (d *defaults) Run(t *testing.T, ctx context.Context) {
	isP384 := cert.IsECDSAKey(elliptic.P384())

	readFile := func(t *testing.T, sentry *procsentry.Sentry, name string) []byte {
		t.Helper()
		bs, err := os.ReadFile(filepath.Join(sentry.CredentialsDir(), name))
		require.NoError(t, err)
		return bs
	}

	// workloads starts two sidecars with default settings and checks their
	// keys, their chain, and that one can invoke the other.
	workloads := func(t *testing.T, sentry *procsentry.Sentry) {
		t.Helper()

		trustAnchors := readFile(t, sentry, "ca.crt")
		issuers, err := cryptopem.DecodePEMCertificates(readFile(t, sentry, "issuer.crt"))
		require.NoError(t, err)

		opts := []daprd.Option{
			daprd.WithMode("standalone"),
			daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_TRUST_ANCHORS", string(trustAnchors))),
			daprd.WithSentryAddress(sentry.Address()),
			daprd.WithEnableMTLS(true),
			daprd.WithAppPort(d.app.Port()),
		}
		callee := daprd.New(t, opts...)
		caller := daprd.New(t, opts...)

		for _, sidecar := range []*daprd.Daprd{callee, caller} {
			sidecar.Run(t, ctx)
			t.Cleanup(func() { sidecar.Cleanup(t) })
			sidecar.WaitUntilRunning(t, ctx)

			leaf := cert.CaptureServingCert(t, ctx, "localhost:"+strconv.Itoa(sidecar.InternalGRPCPort()))
			assert.True(t, isP384(leaf.PublicKey), "daprd key is %T", leaf.PublicKey)
			require.NoError(t, leaf.CheckSignatureFrom(issuers[0]))
		}

		caller.HTTPGet2xx(t, ctx, "/v1.0/invoke/"+callee.AppID()+"/method/hello")
	}

	t.Run("fresh install", func(t *testing.T) {
		d.fresh.WaitUntilRunning(t, ctx)

		for _, name := range []string{"ca.crt", "issuer.crt"} {
			certs, err := cryptopem.DecodePEMCertificates(readFile(t, d.fresh, name))
			require.NoError(t, err)
			require.Len(t, certs, 1)
			assert.True(t, isP384(certs[0].PublicKey), "%s key is %T", name, certs[0].PublicKey)
			assert.Equal(t, x509.ECDSAWithSHA384, certs[0].SignatureAlgorithm, name)
		}

		issKey, err := cryptopem.DecodePEMPrivateKey(readFile(t, d.fresh, "issuer.key"))
		require.NoError(t, err)
		assert.True(t, isP384(issKey.Public()), "issuer private key is %T", issKey)

		jwtKey, err := cryptopem.DecodePEMPrivateKey(readFile(t, d.fresh, "jwt.key"))
		require.NoError(t, err)
		rsaKey, ok := jwtKey.(*rsa.PrivateKey)
		require.True(t, ok, "JWT signing key is %T", jwtKey)
		assert.Equal(t, 3072, rsaKey.N.BitLen())

		sentryCert := cert.CaptureServingCert(t, ctx, d.fresh.Address())
		assert.True(t, isP384(sentryCert.PublicKey), "sentry key is %T", sentryCert.PublicKey)

		workloads(t, d.fresh)
	})

	t.Run("existing Ed25519 CA is kept and signs P-384 workload keys", func(t *testing.T) {
		d.stored.WaitUntilRunning(t, ctx)
		workloads(t, d.stored)

		bundle := d.stored.CABundle().X509
		assert.IsType(t, ed25519.PublicKey{}, bundle.IssChain[0].PublicKey)
		for name, want := range map[string][]byte{
			"ca.crt":     bundle.TrustAnchors,
			"issuer.crt": bundle.IssChainPEM,
			"issuer.key": bundle.IssKeyPEM,
		} {
			assert.Equal(t, want, readFile(t, d.stored, name), "%s was rewritten", name)
		}
	})
}
