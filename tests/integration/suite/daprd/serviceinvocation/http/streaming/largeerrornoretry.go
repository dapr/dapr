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

package streaming

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(largeerrornoretry))
}

// largeerrornoretry tests that a non-2xx response whose body is larger than
// the caller sidecar's max body size is streamed to the caller in full and
// not retried, because the sidecar does not buffer it, while a smaller error
// body is still retried by the resiliency policy.
type largeerrornoretry struct {
	daprdSender   *daprd.Daprd
	daprdReceiver *daprd.Daprd

	largeBody  []byte
	smallCalls atomic.Int32
	largeCalls atomic.Int32
}

func (l *largeerrornoretry) Setup(t *testing.T) []framework.Option {
	// Twice the sender's max body size.
	l.largeBody = bytes.Repeat([]byte("0123456789abcdef"), 2<<20/16)

	receiverApp := app.New(t,
		app.WithHandlerFunc("/small-fail", func(w http.ResponseWriter, r *http.Request) {
			l.smallCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("small error"))
		}),
		app.WithHandlerFunc("/large-fail", func(w http.ResponseWriter, r *http.Request) {
			l.largeCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			w.Write(l.largeBody)
		}),
	)

	l.daprdReceiver = daprd.New(t,
		daprd.WithAppPort(receiverApp.Port()),
	)

	l.daprdSender = daprd.New(t,
		daprd.WithMaxBodySize("1Mi"),
		daprd.WithConfigManifests(t, `
apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: errorcodes
spec:
  metrics:
    enabled: true
    recordErrorCodes: true
`),
		daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: Resiliency
metadata:
  name: myresiliency
spec:
  policies:
    retries:
      retrypolicy:
        policy: constant
        duration: 1ms
        maxRetries: 3
  targets:
    apps:
      %s:
        retry: retrypolicy
`, l.daprdReceiver.AppID())),
	)

	return []framework.Option{
		framework.WithProcesses(receiverApp, l.daprdReceiver, l.daprdSender),
	}
}

func (l *largeerrornoretry) Run(t *testing.T, ctx context.Context) {
	l.daprdSender.WaitUntilRunning(t, ctx)
	l.daprdReceiver.WaitUntilRunning(t, ctx)

	httpClient := client.HTTP(t)

	invoke := func(method string) []byte {
		url := fmt.Sprintf("http://%s/v1.0/invoke/%s/method/%s",
			l.daprdSender.HTTPAddress(), l.daprdReceiver.AppID(), method)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("fixed body"))
		require.NoError(t, err)

		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return body
	}

	// 1 initial call and 3 retries.
	assert.Equal(t, "small error", string(invoke("small-fail")))
	assert.Equal(t, int32(4), l.smallCalls.Load())

	assert.True(t, bytes.Equal(l.largeBody, invoke("large-fail")), "large error body was not relayed in full")
	assert.Equal(t, int32(1), l.largeCalls.Load())

	// Both failed invocations are counted, buffered or not.
	assert.InDelta(t, 2.0, l.daprdSender.Metrics(t, ctx).SumWithLabels("dapr_error_code_total", "error_code:ERR_DIRECT_INVOKE"), 0)
}
