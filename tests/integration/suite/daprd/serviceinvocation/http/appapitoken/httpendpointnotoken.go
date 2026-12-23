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

package appapitoken

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(httpendpointnotoken))
}

// httpendpointnotoken asserts that the app API token, which authenticates
// daprd to its own app, is not sent to a non-Dapr endpoint invoked either by
// HTTPEndpoint resource name or by http(s):// URL.
type httpendpointnotoken struct {
	daprd *daprd.Daprd
	srv   *prochttp.HTTP
	ch    chan http.Header
}

func (h *httpendpointnotoken) Setup(t *testing.T) []framework.Option {
	h.ch = make(chan http.Header, 1)
	h.srv = prochttp.New(t,
		prochttp.WithHandlerFunc("/helloworld", func(w http.ResponseWriter, r *http.Request) {
			h.ch <- r.Header
		}),
	)

	h.daprd = daprd.New(t,
		daprd.WithAppAPIToken(t, "abc"),
		daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: HTTPEndpoint
metadata:
  name: mywebsite
spec:
  baseUrl: http://localhost:%d
`, h.srv.Port())),
	)

	return []framework.Option{
		framework.WithProcesses(h.srv, h.daprd),
	}
}

func (h *httpendpointnotoken) Run(t *testing.T, ctx context.Context) {
	h.daprd.WaitUntilRunning(t, ctx)

	for _, target := range []string{
		"mywebsite",
		fmt.Sprintf("http://localhost:%d", h.srv.Port()),
	} {
		t.Run(target, func(t *testing.T) {
			url := fmt.Sprintf("http://%s/v1.0/invoke/%s/method/helloworld", h.daprd.HTTPAddress(), target)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			require.NoError(t, err)
			resp, err := client.HTTP(t).Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)

			select {
			case header := <-h.ch:
				require.Empty(t, header.Values("dapr-api-token"))
			case <-time.After(5 * time.Second):
				assert.Fail(t, "timed out waiting for header")
			}
		})
	}
}
