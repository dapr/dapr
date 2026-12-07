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

package kubernetes

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/modes"
	sentrypbv1 "github.com/dapr/dapr/pkg/proto/sentry/v1"
	"github.com/dapr/dapr/pkg/sentry/server/ca/bundle"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/metrics"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/dapr/tests/integration/suite/sentry/utils"
)

func init() {
	suite.Register(new(tokenReviewBurst))
}

// tokenReviewBurst tests that a burst of sign requests with invalid tokens
// does not use up a client-side rate limit on token reviews, which would make
// Sentry refuse the requests of legitimate workloads.
type tokenReviewBurst struct {
	sentry *sentry.Sentry
}

func (b *tokenReviewBurst) Setup(t *testing.T) []framework.Option {
	_, rootKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	jwtKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	x509bundle, err := bundle.GenerateX509(bundle.OptionsX509{
		X509RootKey:      rootKey,
		TrustDomain:      "integration.test.dapr.io",
		AllowedClockSkew: time.Second * 20,
		OverrideCATTL:    nil,
	})
	require.NoError(t, err)
	jwtbundle, err := bundle.GenerateJWT(bundle.OptionsJWT{
		JWTRootKey:  jwtKey,
		TrustDomain: "integration.test.dapr.io",
	})
	require.NoError(t, err)
	bundle := bundle.Bundle{
		X509: x509bundle,
		JWT:  jwtbundle,
	}

	kubeAPI := utils.KubeAPI(t, utils.KubeAPIOptions{
		Bundle:         bundle,
		Namespace:      "mynamespace",
		ServiceAccount: "myserviceaccount",
		AppID:          "myappid",
	})

	b.sentry = sentry.New(t,
		sentry.WithWriteConfig(false),
		sentry.WithKubeconfig(kubeAPI.KubeconfigPath(t)),
		sentry.WithNamespace("sentrynamespace"),
		sentry.WithMode(string(modes.KubernetesMode)),
		sentry.WithExecOptions(
			// Enable Kubernetes validator.
			exec.WithEnvVars(t, "KUBERNETES_SERVICE_HOST", "anything"),
		),
		sentry.WithCABundle(bundle),
		sentry.WithTrustDomain("integration.test.dapr.io"),
	)

	return []framework.Option{
		framework.WithProcesses(b.sentry, kubeAPI),
	}
}

func (b *tokenReviewBurst) Run(t *testing.T, ctx context.Context) {
	b.sentry.WaitUntilRunning(t, ctx)

	conn := b.sentry.DialGRPC(t, ctx, "spiffe://integration.test.dapr.io/ns/sentrynamespace/dapr-sentry")
	sclient := sentrypbv1.NewCAClient(conn)

	_, pk, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	csrDer, err := x509.CreateCertificateRequest(rand.Reader, new(x509.CertificateRequest), pk)
	require.NoError(t, err)
	csr := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDer})

	// At the old limit of 5 token reviews per second, this many requests is a
	// backlog of a minute. Each one passes request validation, so it reaches
	// the token review, and is only refused afterwards because its token does
	// not parse. They are left open until the end of the test.
	const burst = 300
	burstCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	for range burst {
		go sclient.SignCertificate(burstCtx, &sentrypbv1.SignCertificateRequest{
			Id:                        "myappid",
			Namespace:                 "mynamespace",
			CertificateSigningRequest: csr,
			TokenValidator:            sentrypbv1.SignCertificateRequest_KUBERNETES,
			Token:                     "not a token",
		})
	}

	httpClient := client.HTTP(t)
	metricsURL := fmt.Sprintf("http://localhost:%d/metrics", b.sentry.MetricsPort())
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		received := metrics.New(c, ctx, httpClient, metricsURL).
			SumWithLabels("dapr_sentry_cert_sign_request_received_total")
		assert.GreaterOrEqual(c, received, float64(burst))
	}, time.Second*20, time.Millisecond*10)

	// A legitimate request is served while the burst is still outstanding.
	// It runs on the side so the test does not block behind a rate limiter.
	type result struct {
		resp *sentrypbv1.SignCertificateResponse
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		resp, serr := sclient.SignCertificate(ctx, &sentrypbv1.SignCertificateRequest{ //nolint:gosec
			Id:                        "myappid",
			Namespace:                 "mynamespace",
			CertificateSigningRequest: csr,
			TokenValidator:            sentrypbv1.SignCertificateRequest_KUBERNETES,
			Token:                     `{"kubernetes.io":{"pod":{"name":"mypod"}}}`,
		})
		resCh <- result{resp: resp, err: serr}
	}()

	var res result
	require.Eventually(t, func() bool {
		select {
		case res = <-resCh:
			return true
		default:
			return false
		}
	}, time.Second*10, time.Millisecond*10, "the request was not served while the burst was outstanding")
	require.NoError(t, res.err)
	require.NotEmpty(t, res.resp.GetWorkloadCertificate())
}
