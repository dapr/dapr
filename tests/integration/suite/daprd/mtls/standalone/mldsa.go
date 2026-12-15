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
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/cert"
	fclient "github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(mldsa))
}

// mldsa runs Sentry with an ML-DSA-65 CA, placement and scheduler under it,
// two daprds with ML-DSA-65 workload keys and one with the default
// (classical) workload key.
type mldsa struct {
	sentry    *sentry.Sentry
	placement *placement.Placement
	scheduler *scheduler.Scheduler
	daprdA    *daprd.Daprd
	daprdB    *daprd.Daprd
	daprdC    *daprd.Daprd
}

func (m *mldsa) Setup(t *testing.T) []framework.Option {
	m.sentry = sentry.New(t, sentry.WithCAKeyAlgorithm("mldsa65"))

	m.placement = placement.New(t, placement.WithSentry(t, m.sentry))
	m.scheduler = scheduler.New(t,
		scheduler.WithSentry(m.sentry),
		scheduler.WithID("dapr-scheduler-server-0"),
	)

	newApp := func(name string) *prochttp.HTTP {
		handler := http.NewServeMux()
		handler.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(name))
		})
		return prochttp.New(t, prochttp.WithHandler(handler))
	}
	appB, appC := newApp("b"), newApp("c")

	common := []daprd.Option{
		daprd.WithMode("standalone"),
		daprd.WithSentry(t, m.sentry),
		daprd.WithPlacement(m.placement),
		daprd.WithScheduler(m.scheduler),
	}

	m.daprdA = daprd.New(t, append(common,
		daprd.WithAppID("a"),
		daprd.WithWorkloadKeyAlgorithm("mldsa65"),
		daprd.WithInMemoryActorStateStore("mystore"),
	)...)
	m.daprdB = daprd.New(t, append(common,
		daprd.WithAppID("b"),
		daprd.WithWorkloadKeyAlgorithm("mldsa65"),
		daprd.WithAppPort(appB.Port()),
	)...)
	m.daprdC = daprd.New(t, append(common,
		daprd.WithAppID("c"),
		daprd.WithAppPort(appC.Port()),
	)...)

	return []framework.Option{
		framework.WithProcesses(m.sentry, m.placement, m.scheduler, appB, appC, m.daprdA, m.daprdB, m.daprdC),
	}
}

func (m *mldsa) Run(t *testing.T, ctx context.Context) {
	m.sentry.WaitUntilRunning(t, ctx)
	m.placement.WaitUntilRunning(t, ctx)
	m.scheduler.WaitUntilRunning(t, ctx)
	m.daprdA.WaitUntilRunning(t, ctx)
	m.daprdB.WaitUntilRunning(t, ctx)
	m.daprdC.WaitUntilRunning(t, ctx)

	issuer := m.sentry.CABundle().X509.IssChain[0]
	require.Equal(t, x509.MLDSA65, issuer.SignatureAlgorithm)
	require.Equal(t, x509.MLDSA, issuer.PublicKeyAlgorithm)

	t.Run("serving certificates are issued by the ML-DSA issuer", func(t *testing.T) {
		for name, tc := range map[string]struct {
			addr   string
			keyAlg x509.PublicKeyAlgorithm
		}{
			"daprd with an ML-DSA-65 key": {m.daprdB.InternalGRPCAddress(), x509.MLDSA},
			"daprd with the default key":  {m.daprdC.InternalGRPCAddress(), x509.ECDSA},
			"placement":                   {m.placement.Address(), x509.ECDSA},
			"scheduler":                   {m.scheduler.Address(), x509.ECDSA},
		} {
			t.Run(name, func(t *testing.T) {
				crt := cert.CaptureServingCert(t, ctx, tc.addr)
				assert.Equal(t, x509.MLDSA65, crt.SignatureAlgorithm)
				assert.Equal(t, tc.keyAlg, crt.PublicKeyAlgorithm)
				require.NoError(t, crt.CheckSignatureFrom(issuer))
			})
		}
	})

	t.Run("a TLS 1.2 client is refused whatever the leaf key", func(t *testing.T) {
		handshake := func(addr string) error {
			raw, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", addr)
			require.NoError(t, err)
			conn := tls.Client(raw, &tls.Config{
				//nolint:gosec
				InsecureSkipVerify: true,
				MaxVersion:         tls.VersionTLS12,
			})
			defer conn.Close()
			return conn.HandshakeContext(ctx)
		}

		require.ErrorContains(t, handshake(m.daprdC.InternalGRPCAddress()), "protocol version not supported")
		require.ErrorContains(t, handshake(m.daprdB.InternalGRPCAddress()), "protocol version not supported")
	})

	t.Run("service invocation", func(t *testing.T) {
		httpClient := fclient.HTTP(t)
		for _, pair := range []struct {
			caller, callee *daprd.Daprd
		}{
			{m.daprdA, m.daprdB},
			{m.daprdA, m.daprdC},
			{m.daprdC, m.daprdB},
		} {
			t.Run(pair.caller.AppID()+" to "+pair.callee.AppID(), func(t *testing.T) {
				reqURL := fmt.Sprintf("http://localhost:%d/v1.0/invoke/%s/method/hello", pair.caller.HTTPPort(), pair.callee.AppID())
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
				require.NoError(t, err)
				resp, err := httpClient.Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				assert.Equal(t, http.StatusOK, resp.StatusCode, string(body))
				assert.Equal(t, pair.callee.AppID(), string(body))
			})
		}
	})

	t.Run("workflow through placement and scheduler", func(t *testing.T) {
		r := task.NewTaskRegistry()
		r.AddWorkflowN("mldsa", func(ctx *task.WorkflowContext) (any, error) {
			var output string
			err := ctx.CallActivity("hello", task.WithActivityInput("Dapr")).Await(&output)
			return output, err
		})
		r.AddActivityN("hello", func(ctx task.ActivityContext) (any, error) {
			var name string
			if err := ctx.GetInput(&name); err != nil {
				return nil, err
			}
			return "Hello, " + name + "!", nil
		})

		backendClient := client.NewTaskHubGrpcClient(m.daprdA.GRPCConn(t, ctx), logger.New(t))
		taskhubCtx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		require.NoError(t, backendClient.StartWorkItemListener(taskhubCtx, r))

		id, err := backendClient.ScheduleNewWorkflow(ctx, "mldsa")
		require.NoError(t, err)
		metadata, err := backendClient.WaitForWorkflowCompletion(ctx, id, api.WithFetchPayloads(true))
		require.NoError(t, err)
		assert.True(t, api.WorkflowMetadataIsComplete(metadata))
		assert.Equal(t, `"Hello, Dapr!"`, metadata.GetOutput().GetValue())
	})
}
