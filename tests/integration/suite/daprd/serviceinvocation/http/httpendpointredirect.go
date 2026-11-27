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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(httpendpointredirect))
}

// httpendpointredirect asserts that the headers configured on an HTTPEndpoint
// resource, which are credentials for its baseUrl, follow a redirect within
// that origin but are not sent to another origin the endpoint redirects to.
type httpendpointredirect struct {
	daprd *daprd.Daprd

	sameOrigin  chan http.Header
	otherOrigin chan http.Header
}

func (h *httpendpointredirect) Setup(t *testing.T) []framework.Option {
	h.sameOrigin = make(chan http.Header, 1)
	h.otherOrigin = make(chan http.Header, 1)

	other := prochttp.New(t,
		prochttp.WithHandlerFunc("/landing", func(_ http.ResponseWriter, r *http.Request) {
			h.otherOrigin <- r.Header
		}),
	)

	// Only the port differs, so net/http by itself keeps every header.
	endpoint := prochttp.New(t,
		prochttp.WithHandlerFunc("/landing", func(_ http.ResponseWriter, r *http.Request) {
			h.sameOrigin <- r.Header
		}),
		prochttp.WithHandlerFunc("/same", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/landing", http.StatusFound)
		}),
		prochttp.WithHandlerFunc("/cross", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, fmt.Sprintf("http://localhost:%d/landing", other.Port()), http.StatusFound)
		}),
	)

	h.daprd = daprd.New(t,
		daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: HTTPEndpoint
metadata:
  name: mywebsite
spec:
  baseUrl: http://localhost:%d
  headers:
  - name: X-Api-Key
    value: mysecret
  - name: Authorization
    value: Bearer mysecret
`, endpoint.Port())),
	)

	return []framework.Option{
		framework.WithProcesses(other, endpoint, h.daprd),
	}
}

func (h *httpendpointredirect) Run(t *testing.T, ctx context.Context) {
	h.daprd.WaitUntilRunning(t, ctx)

	// The app does not follow redirects itself, so a request reaching a
	// landing handler was sent by daprd.
	httpClient := client.HTTP(t)
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	invoke := func(method string) {
		url := fmt.Sprintf("http://%s/v1.0/invoke/mywebsite/method/%s", h.daprd.HTTPAddress(), method)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	}

	invoke("same")
	require.Len(t, h.sameOrigin, 1)
	header := <-h.sameOrigin
	assert.Equal(t, "mysecret", header.Get("X-Api-Key"))
	assert.Equal(t, "Bearer mysecret", header.Get("Authorization"))

	invoke("cross")
	require.Len(t, h.otherOrigin, 1)
	header = <-h.otherOrigin
	assert.Empty(t, header.Values("X-Api-Key"))
	assert.Empty(t, header.Values("Authorization"))
}
