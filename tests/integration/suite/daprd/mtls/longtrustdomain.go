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

package mtls

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	sentryv1pb "github.com/dapr/dapr/pkg/proto/sentry/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/grpc/sentry"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(longtrustdomain))
}

// longtrustdomain tests that a daprd whose certificate has a SPIFFE trust
// domain longer than 255 bytes can call, and be called by, another daprd
// without either of them crashing.
type longtrustdomain struct {
	sentry *sentry.Sentry
	long   *daprd.Daprd
	normal *daprd.Daprd
}

func (l *longtrustdomain) Setup(t *testing.T) []framework.Option {
	longTD := strings.Repeat("a", 300) + ".com"

	l.sentry = sentry.New(t, sentry.WithSignCertificateFn(
		func(_ context.Context, req *sentryv1pb.SignCertificateRequest) (*sentryv1pb.SignCertificateResponse, error) {
			der, _ := pem.Decode(req.GetCertificateSigningRequest())
			require.NotNil(t, der)
			csr, err := x509.ParseCertificateRequest(der.Bytes)
			require.NoError(t, err)

			td := "localhost"
			if req.GetId() == l.long.AppID() {
				td = longTD
			}

			notAfter := time.Now().Add(time.Hour)
			cert := x509.Certificate{
				SerialNumber: big.NewInt(1),
				NotBefore:    time.Now().Add(-time.Minute),
				NotAfter:     notAfter,
				KeyUsage:     x509.KeyUsageDigitalSignature,
				URIs: []*url.URL{
					spiffeid.RequireFromString("spiffe://" + td + "/ns/default/" + req.GetId()).URL(),
				},
			}

			signed, err := x509.CreateCertificate(rand.Reader, &cert, l.sentry.Bundle().X509.IssChain[0], csr.PublicKey, l.sentry.Bundle().X509.IssKey)
			require.NoError(t, err)
			signedPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signed})

			return &sentryv1pb.SignCertificateResponse{
				WorkloadCertificate: append(signedPEM, l.sentry.Bundle().X509.IssChainPEM...),
				ValidUntil:          timestamppb.New(notAfter),
			}, nil
		},
	))

	newApp := func() *app.App {
		return app.New(t, app.WithHandlerFunc("/hello", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
	}
	longApp, normalApp := newApp(), newApp()

	newDaprd := func(a *app.App) *daprd.Daprd {
		return daprd.New(t,
			daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_TRUST_ANCHORS", string(l.sentry.Bundle().X509.TrustAnchors))),
			daprd.WithSentryAddress(l.sentry.Address(t)),
			daprd.WithEnableMTLS(true),
			daprd.WithAppPort(a.Port()),
		)
	}
	l.long = newDaprd(longApp)
	l.normal = newDaprd(normalApp)

	return []framework.Option{
		framework.WithProcesses(l.sentry, longApp, normalApp, l.long, l.normal),
	}
}

func (l *longtrustdomain) Run(t *testing.T, ctx context.Context) {
	l.long.WaitUntilRunning(t, ctx)
	l.normal.WaitUntilRunning(t, ctx)

	httpClient := client.HTTP(t)

	invoke := func(t *testing.T, caller, callee *daprd.Daprd) {
		t.Helper()
		reqURL := fmt.Sprintf("http://localhost:%d/v1.0/invoke/%s/method/hello", caller.HTTPPort(), callee.AppID())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	}

	// Twice in each direction: a daprd that crashed on the first call cannot
	// serve the second.
	for range 2 {
		invoke(t, l.long, l.normal)
		invoke(t, l.normal, l.long)
	}
}
