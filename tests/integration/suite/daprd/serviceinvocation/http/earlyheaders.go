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

package http

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(earlyheaders))
}

// earlyheaders tests that the status code and headers of an invoked app's
// response reach the caller as soon as the app has flushed them, before the
// app writes its first body byte, through the app's own sidecar and through
// another one. See dapr/dapr#11370.
type earlyheaders struct {
	app    *app.App
	callee *daprd.Daprd
	caller *daprd.Daprd

	// release holds, by request id, the channel that lets the app write its
	// first body byte.
	release sync.Map
	nextID  atomic.Int64
}

func (e *earlyheaders) Setup(t *testing.T) []framework.Option {
	e.app = app.New(t,
		app.WithHandlerFunc("/hold", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)

			ch, ok := e.release.Load(r.URL.Query().Get("id"))
			if !assert.True(t, ok, "no release channel for request %q", r.URL.RawQuery) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}

			if strings.EqualFold(r.Header.Get("Accept"), "text/event-stream") {
				w.Header().Set("Content-Type", "text/event-stream")
			} else {
				w.Header().Set("Content-Type", "application/json")
			}
			w.Header().Set("X-Early", "yes")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()

			select {
			case <-ch.(chan struct{}):
			case <-r.Context().Done():
				return
			}

			fmt.Fprint(w, "data: 1\n\n")
			w.(http.Flusher).Flush()
		}),
		app.WithHandlerFunc("/empty", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}),
	)

	// Tracing makes daprd add traceparent to its responses, which it must
	// still do when it sends the headers early.
	tracing := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: tracing
spec:
  tracing:
    samplingRate: "1"
`
	e.callee = daprd.New(t, daprd.WithAppPort(e.app.Port()), daprd.WithConfigManifests(t, tracing))
	e.caller = daprd.New(t, daprd.WithConfigManifests(t, tracing))

	return []framework.Option{
		framework.WithProcesses(e.app, e.callee, e.caller),
	}
}

func (e *earlyheaders) Run(t *testing.T, ctx context.Context) {
	e.callee.WaitUntilRunning(t, ctx)
	e.caller.WaitUntilRunning(t, ctx)

	httpClient := client.HTTPWithTimeout(t, time.Minute)

	// The app sends its headers at once, so they arrive in milliseconds
	// unless something on the way holds them for the first body byte.
	const headerWait = 5 * time.Second

	routes := []struct {
		name    string
		url     string
		viaDapr bool
	}{
		// A control: the app itself sends its headers before its body.
		{"app", fmt.Sprintf("http://localhost:%d", e.app.Port()), false},
		{"own sidecar", fmt.Sprintf("http://%s/v1.0/invoke/%s/method", e.callee.HTTPAddress(), e.callee.AppID()), true},
		{"remote sidecar", fmt.Sprintf("http://%s/v1.0/invoke/%s/method", e.caller.HTTPAddress(), e.callee.AppID()), true},
	}

	requests := []struct {
		name   string
		method string
		accept string
		body   string
	}{
		{"get sse", http.MethodGet, "text/event-stream", ""},
		{"get", http.MethodGet, "*/*", ""},
		{"post json sse", http.MethodPost, "text/event-stream", `{"a":1}`},
		{"post json", http.MethodPost, "*/*", `{"a":1}`},
	}

	for _, route := range routes {
		for _, request := range requests {
			t.Run(route.name+"/"+request.name, func(t *testing.T) {
				id := strconv.FormatInt(e.nextID.Add(1), 10)
				release := make(chan struct{})
				e.release.Store(id, release)
				var releaseOnce sync.Once
				releaseApp := func() { releaseOnce.Do(func() { close(release) }) }
				t.Cleanup(releaseApp)

				var body io.Reader
				if request.body != "" {
					body = strings.NewReader(request.body)
				}
				req, err := http.NewRequestWithContext(ctx, request.method, route.url+"/hold?id="+id, body)
				require.NoError(t, err)
				req.Header.Set("Accept", request.accept)
				if request.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}

				type result struct {
					resp *http.Response
					err  error
				}
				resCh := make(chan result, 1)
				start := time.Now()
				go func() {
					//nolint:bodyclose
					resp, doErr := httpClient.Do(req)
					resCh <- result{resp, doErr}
				}()

				var res result
				select {
				case res = <-resCh:
				case <-time.After(headerWait):
					releaseApp()
					res = <-resCh
					assert.Failf(t, "response headers held until the first body byte",
						"no status or headers after %s while the app held its body; they came %s after the request, once the app wrote its first byte",
						headerWait, time.Since(start).Round(time.Millisecond))
				}
				require.NoError(t, res.err)
				defer res.resp.Body.Close()

				assert.Equal(t, http.StatusOK, res.resp.StatusCode)
				assert.Equal(t, "yes", res.resp.Header.Get("X-Early"))
				if route.viaDapr {
					assert.NotEmpty(t, res.resp.Header.Get("traceparent"))
				}

				releaseApp()
				got, err := io.ReadAll(res.resp.Body)
				require.NoError(t, err)
				assert.Equal(t, "data: 1\n\n", string(got))
			})
		}

		// An event stream that ends without a body still gets its status.
		t.Run(route.name+"/get sse empty", func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, route.url+"/empty", nil)
			require.NoError(t, err)
			req.Header.Set("Accept", "text/event-stream")

			resp, err := httpClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode, string(got))
			assert.Empty(t, got)
		})
	}
}
