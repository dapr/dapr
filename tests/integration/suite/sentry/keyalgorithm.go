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
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sentryv1pb "github.com/dapr/dapr/pkg/proto/sentry/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/cert"
	"github.com/dapr/dapr/tests/integration/framework/process"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	procsentry "github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
	cryptopem "github.com/dapr/kit/crypto/pem"
)

func init() {
	suite.Register(new(keyalgorithm))
}

// keyalgorithm tests that Sentry generates its CA with --ca-key-algorithm,
// that workloads can pick their own key algorithm, and that Sentry refuses to
// sign keys which are not allowed.
type keyalgorithm struct {
	generated map[string]*procsentry.Sentry
	given     *procsentry.Sentry
}

func ecKey(curve elliptic.Curve) func(crypto.PublicKey) bool {
	return func(pub crypto.PublicKey) bool {
		key, ok := pub.(*ecdsa.PublicKey)
		return ok && key.Curve == curve
	}
}

var caKeyAlgorithms = map[string]func(crypto.PublicKey) bool{
	"ed25519": func(pub crypto.PublicKey) bool {
		_, ok := pub.(ed25519.PublicKey)
		return ok
	},
	"ecdsa-p256": ecKey(elliptic.P256()),
	"ecdsa-p384": ecKey(elliptic.P384()),
	"rsa-3072": func(pub crypto.PublicKey) bool {
		key, ok := pub.(*rsa.PublicKey)
		return ok && key.N.BitLen() == 3072
	},
	"mldsa65": mldsaKey(mldsa.MLDSA65()),
	"mldsa87": mldsaKey(mldsa.MLDSA87()),
}

func mldsaKey(params mldsa.Parameters) func(crypto.PublicKey) bool {
	return func(pub crypto.PublicKey) bool {
		key, ok := pub.(*mldsa.PublicKey)
		return ok && key.Parameters() == params
	}
}

func (k *keyalgorithm) Setup(t *testing.T) []framework.Option {
	k.given = procsentry.New(t)
	procs := make([]process.Interface, 0, 1+len(caKeyAlgorithms))
	procs = append(procs, k.given)

	k.generated = make(map[string]*procsentry.Sentry)
	for alg := range caKeyAlgorithms {
		k.generated[alg] = procsentry.New(t,
			procsentry.WithWriteTrustBundle(false),
			procsentry.WithCAKeyAlgorithm(alg),
		)
		procs = append(procs, k.generated[alg])
	}

	return []framework.Option{framework.WithProcesses(procs...)}
}

func (k *keyalgorithm) Run(t *testing.T, ctx context.Context) {
	for alg, isAlg := range caKeyAlgorithms {
		t.Run(alg, func(t *testing.T) {
			sentry := k.generated[alg]
			sentry.WaitUntilRunning(t, ctx)

			readCerts := func(name string) []*x509.Certificate {
				bs, err := os.ReadFile(filepath.Join(sentry.CredentialsDir(), name))
				require.NoError(t, err)
				certs, err := cryptopem.DecodePEMCertificates(bs)
				require.NoError(t, err)
				return certs
			}

			roots := readCerts("ca.crt")
			require.Len(t, roots, 1)
			assert.True(t, isAlg(roots[0].PublicKey), "root key is %T", roots[0].PublicKey)

			issuers := readCerts("issuer.crt")
			require.Len(t, issuers, 1)
			assert.True(t, isAlg(issuers[0].PublicKey), "issuer key is %T", issuers[0].PublicKey)

			rootPool := x509.NewCertPool()
			rootPool.AddCert(roots[0])
			_, err := issuers[0].Verify(x509.VerifyOptions{Roots: rootPool})
			require.NoError(t, err)

			issKeyPEM, err := os.ReadFile(filepath.Join(sentry.CredentialsDir(), "issuer.key"))
			require.NoError(t, err)
			issKey, err := cryptopem.DecodePEMPrivateKey(issKeyPEM)
			require.NoError(t, err)
			assert.True(t, isAlg(issKey.Public()), "issuer private key is %T", issKey)

			// Sentry's own identity keeps the default workload key algorithm.
			sentryCert := cert.CaptureServingCert(t, ctx, sentry.Address())
			assert.True(t, ecKey(elliptic.P384())(sentryCert.PublicKey), "sentry key is %T", sentryCert.PublicKey)
			require.NoError(t, sentryCert.CheckSignatureFrom(issuers[0]))

			sidecar := daprd.New(t,
				daprd.WithAppID("keyalgorithm"),
				daprd.WithMode("standalone"),
				daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_TRUST_ANCHORS", string(pem.EncodeToMemory(&pem.Block{
					Type: "CERTIFICATE", Bytes: roots[0].Raw,
				})))),
				daprd.WithSentryAddress(sentry.Address()),
				daprd.WithEnableMTLS(true),
				daprd.WithWorkloadKeyAlgorithm("ecdsa-p384"),
			)
			sidecar.Run(t, ctx)
			t.Cleanup(func() { sidecar.Cleanup(t) })
			sidecar.WaitUntilRunning(t, ctx)

			daprdCert := cert.CaptureServingCert(t, ctx, "localhost:"+strconv.Itoa(sidecar.InternalGRPCPort()))
			assert.True(t, ecKey(elliptic.P384())(daprdCert.PublicKey), "daprd key is %T", daprdCert.PublicKey)
			require.NoError(t, daprdCert.CheckSignatureFrom(issuers[0]))
			require.Len(t, daprdCert.URIs, 1)
			assert.Equal(t, "spiffe://public/ns/default/keyalgorithm", daprdCert.URIs[0].String())
		})
	}

	t.Run("a CSR with a key that is not allowed is rejected", func(t *testing.T) {
		k.given.WaitUntilRunning(t, ctx)
		client := sentryv1pb.NewCAClient(k.given.DialGRPC(t, ctx, "spiffe://localhost/ns/default/dapr-sentry"))

		rsa1024, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec
		require.NoError(t, err)
		p224, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
		require.NoError(t, err)
		rsa2048, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)

		sign := func(key crypto.Signer) error {
			csr, cerr := x509.CreateCertificateRequest(rand.Reader, new(x509.CertificateRequest), key)
			require.NoError(t, cerr)
			_, cerr = client.SignCertificate(ctx, &sentryv1pb.SignCertificateRequest{
				Id:                        "myapp",
				Namespace:                 "default",
				CertificateSigningRequest: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}),
				TokenValidator:            sentryv1pb.SignCertificateRequest_INSECURE,
			})
			return cerr
		}

		require.NoError(t, sign(rsa2048))

		// A classical CA certifies ML-DSA keys.
		mldsa65, err := mldsa.GenerateKey(mldsa.MLDSA65())
		require.NoError(t, err)
		require.NoError(t, sign(mldsa65))

		err = sign(rsa1024)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		require.ErrorContains(t, err, "unsupported RSA key size 1024")

		err = sign(p224)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
		require.ErrorContains(t, err, "unsupported ECDSA curve P-224")
	})
}
