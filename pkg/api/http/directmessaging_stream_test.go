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
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/api/universal"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	daprt "github.com/dapr/dapr/pkg/testing"
)

func TestDirectMessagingFlushesHeadersBeforeBody(t *testing.T) {
	tests := []struct {
		name   string
		accept string
	}{
		{
			name:   "non-SSE response",
			accept: "*/*",
		},
		{
			name:   "SSE response",
			accept: "text/event-stream",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pr, pw := io.Pipe()
			t.Cleanup(func() { _ = pw.Close() })

			fakeResponse := invokev1.NewInvokeMethodResponse(http.StatusOK, http.StatusText(http.StatusOK), nil).
				WithHTTPHeaders(map[string][]string{"X-Test-Header": {"present"}}).
				WithContentType("text/plain").
				WithRawData(pr)
			t.Cleanup(func() { _ = fakeResponse.Close() })

			mockDirectMessaging := new(daprt.MockDirectMessaging)
			mockDirectMessaging.
				On("Invoke", mock.Anything, "fakeAppID", mock.AnythingOfType("*v1.InvokeMethodRequest")).
				Return(fakeResponse, nil).
				Once()

			testAPI := &api{
				directMessaging: mockDirectMessaging,
				universal: universal.New(universal.Options{
					CompStore:  compstore.New(),
					Resiliency: resiliency.New(nil),
				}),
			}

			server := httptest.NewServer(http.HandlerFunc(testAPI.onDirectMessage))
			t.Cleanup(server.Close)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
				server.URL+"/v1.0/invoke/fakeAppID/method/events", nil)
			require.NoError(t, err)
			req.Header.Set("Accept", tc.accept)

			type doResult struct {
				resp *http.Response
				err  error
			}
			resultCh := make(chan doResult, 1)
			go func() {
				resp, doErr := server.Client().Do(req)
				resultCh <- doResult{resp: resp, err: doErr}
			}()

			var resp *http.Response
			select {
			case res := <-resultCh:
				require.NoError(t, res.err)
				resp = res.resp
			case <-time.After(2 * time.Second):
				_ = pw.Close()
				t.Fatalf("response status and headers were not flushed before the first body byte")
			}
			t.Cleanup(func() { _ = resp.Body.Close() })

			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "present", resp.Header.Get("X-Test-Header"))

			go func() {
				_, _ = pw.Write([]byte("hello"))
				_ = pw.Close()
			}()

			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, "hello", string(body))
		})
	}
}
