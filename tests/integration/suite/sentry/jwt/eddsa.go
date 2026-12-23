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

package jwt

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/sentry/server/ca/bundle"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(eddsa))
}

// eddsa tests that Sentry refuses to start with an Ed25519 JWT signing key
// and the EdDSA algorithm: daprd parses JWT SVIDs with go-spiffe, which does
// not accept EdDSA, so no daprd could obtain an identity from such a Sentry.
type eddsa struct {
	logline *logline.LogLine
}

func (e *eddsa) Setup(t *testing.T) []framework.Option {
	_, x509Key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, jwtKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	x509bundle, err := bundle.GenerateX509(bundle.OptionsX509{X509RootKey: x509Key, TrustDomain: "default"})
	require.NoError(t, err)
	jwtbundle, err := bundle.GenerateJWT(bundle.OptionsJWT{JWTRootKey: jwtKey, TrustDomain: "default"})
	require.NoError(t, err)

	e.logline = logline.New(t, logline.WithStdoutLineContains(
		"unsupported signature algorithm: EdDSA",
	))

	return []framework.Option{
		framework.WithProcesses(e.logline, sentry.New(t,
			sentry.WithMode("standalone"),
			sentry.WithCABundle(bundle.Bundle{X509: x509bundle, JWT: jwtbundle}),
			sentry.WithEnableJWT(true),
			sentry.WithJWTIssuer("https://sentry.example.com"),
			sentry.WithJWTSigningAlgorithm("EdDSA"),
			sentry.WithExecOptions(
				exec.WithExitCode(1),
				exec.WithRunError(func(t *testing.T, err error) {
					require.ErrorContains(t, err, "exit status 1")
				}),
				exec.WithStdout(e.logline.Stdout()),
			),
		)),
	}
}

func (e *eddsa) Run(t *testing.T, ctx context.Context) {
	e.logline.EventuallyFoundAll(t)
}
