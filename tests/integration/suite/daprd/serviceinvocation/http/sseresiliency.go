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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(sseresiliency))
}

// sseresiliency tests an event stream invoked through the app's own sidecar,
// which writes the stream to the caller from inside the resiliency policy.
// Once the status has gone out, a timeout neither retries the call into the
// stream nor writes an error into it, but logs the timeout and counts the
// error. Until then, which without a Content-Type is until the first event,
// a failure is retried and answered with an error. See dapr/dapr#11370.
type sseresiliency struct {
	retry      *daprd.Daprd
	noRetry    *daprd.Daprd
	retryLog   *logline.LogLine
	noRetryLog *logline.LogLine

	// calls counts, by request id, the calls that reached the app.
	calls  sync.Map
	nextID atomic.Int64
}

func (s *sseresiliency) Setup(t *testing.T) []framework.Option {
	srv := app.New(t,
		app.WithHandlerFunc("/hold", func(w http.ResponseWriter, r *http.Request) {
			c, _ := s.calls.LoadOrStore(r.URL.Query().Get("id"), new(atomic.Int32))
			c.(*atomic.Int32).Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: 1\n\n")
			w.(http.Flusher).Flush()
			// Hold the stream open past the sidecar's timeout.
			select {
			case <-r.Context().Done():
			case <-time.After(time.Minute):
			}
		}),
		app.WithHandlerFunc("/notype", func(w http.ResponseWriter, r *http.Request) {
			c, _ := s.calls.LoadOrStore(r.URL.Query().Get("id"), new(atomic.Int32))
			c.(*atomic.Int32).Add(1)
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}),
	)

	retryID := uuid.New().String()
	noRetryID := uuid.New().String()
	resiliency := fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Resiliency
metadata:
  name: sseresiliency
spec:
  policies:
    timeouts:
      stream: 2s
    retries:
      twice:
        policy: constant
        duration: 10ms
        maxRetries: 2
  targets:
    apps:
      %s:
        timeout: stream
        retry: twice
      %s:
        timeout: stream
`, retryID, noRetryID)

	errorCodes := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: errorcodes
spec:
  metrics:
    enabled: true
    recordErrorCodes: true
`

	s.retryLog = logline.New(t, logline.WithCaptureAll())
	s.noRetryLog = logline.New(t, logline.WithCaptureAll())
	s.retry = daprd.New(t,
		daprd.WithAppID(retryID),
		daprd.WithAppPort(srv.Port()),
		daprd.WithResourceFiles(resiliency),
		daprd.WithConfigManifests(t, errorCodes),
		daprd.WithExecOptions(exec.WithStdout(s.retryLog.Stdout()), exec.WithStderr(s.retryLog.Stderr())),
	)
	s.noRetry = daprd.New(t,
		daprd.WithAppID(noRetryID),
		daprd.WithAppPort(srv.Port()),
		daprd.WithResourceFiles(resiliency),
		daprd.WithConfigManifests(t, errorCodes),
		daprd.WithExecOptions(exec.WithStdout(s.noRetryLog.Stdout()), exec.WithStderr(s.noRetryLog.Stderr())),
	)

	return []framework.Option{
		framework.WithProcesses(s.retryLog, s.noRetryLog, srv, s.retry, s.noRetry),
	}
}

func (s *sseresiliency) Run(t *testing.T, ctx context.Context) {
	s.retry.WaitUntilRunning(t, ctx)
	s.noRetry.WaitUntilRunning(t, ctx)

	httpClient := client.HTTPWithTimeout(t, time.Minute)

	sidecars := []struct {
		name     string
		daprd    *daprd.Daprd
		log      *logline.LogLine
		attempts int32
	}{
		{"with retries", s.retry, s.retryLog, 3},
		{"without retries", s.noRetry, s.noRetryLog, 1},
	}

	for _, sidecar := range sidecars {
		url := fmt.Sprintf("http://%s/v1.0/invoke/%s/method", sidecar.daprd.HTTPAddress(), sidecar.daprd.AppID())

		t.Run(sidecar.name+"/timeout after the status", func(t *testing.T) {
			errorsBefore := sidecar.daprd.Metrics(t, ctx).SumWithLabels("dapr_error_code_total", "error_code:ERR_DIRECT_INVOKE")
			id := strconv.FormatInt(s.nextID.Add(1), 10)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/hold?id="+id, nil)
			require.NoError(t, err)
			req.Header.Set("Accept", "text/event-stream")
			resp, err := httpClient.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))
			// The event sent before the timeout and nothing more: no second
			// attempt and no error.
			assert.Equal(t, "data: 1\n\n", string(body))
			c, ok := s.calls.Load(id)
			require.True(t, ok)
			assert.Equal(t, int32(1), c.(*atomic.Int32).Load())

			// The sidecar logs the timeout as the cause, even when a retry
			// was stopped, and counts the error as if it had written it.
			sidecar.log.EventuallyContains(t, "HTTP service invocation failed to complete with error: context deadline exceeded", 10*time.Second, 10*time.Millisecond)
			assert.False(t, sidecar.log.Contains("the response to the caller has already started"))
			assert.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.InDelta(c, errorsBefore+1, sidecar.daprd.Metrics(c, ctx).SumWithLabels("dapr_error_code_total", "error_code:ERR_DIRECT_INVOKE"), 0)
			}, 10*time.Second, 10*time.Millisecond)
		})

		t.Run(sidecar.name+"/failure before the first event without a content type", func(t *testing.T) {
			id := strconv.FormatInt(s.nextID.Add(1), 10)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/notype?id="+id, nil)
			require.NoError(t, err)
			req.Header.Set("Accept", "text/event-stream")
			resp, err := httpClient.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())

			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			assert.Contains(t, string(body), `"errorCode":"ERR_DIRECT_INVOKE"`)
			c, ok := s.calls.Load(id)
			require.True(t, ok)
			assert.Equal(t, sidecar.attempts, c.(*atomic.Int32).Load())
		})
	}
}
