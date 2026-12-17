/*
Copyright 2023 The Dapr Authors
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

package urltls

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	xh2c "golang.org/x/net/http2/h2c" //nolint:staticcheck

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(h2chttp))
}

// h2chttp ensures that with app protocol h2c, an http:// URL is still invoked
// over cleartext HTTP/2.
type h2chttp struct {
	daprd *daprd.Daprd
	srv   *prochttp.HTTP
	proto atomic.Int64
}

func (h *h2chttp) Setup(t *testing.T) []framework.Option {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.proto.Store(int64(r.ProtoMajor))
		w.WriteHeader(http.StatusOK)
	})
	h.srv = prochttp.New(t, prochttp.WithHandler(xh2c.NewHandler(handler, new(http2.Server)))) //nolint:staticcheck

	h.daprd = daprd.New(t, daprd.WithAppProtocol("h2c"))

	return []framework.Option{
		framework.WithProcesses(h.srv, h.daprd),
	}
}

func (h *h2chttp) Run(t *testing.T, ctx context.Context) {
	h.daprd.WaitUntilRunning(t, ctx)

	url := fmt.Sprintf("http://%s/v1.0/invoke/http://localhost:%d/method/orders", h.daprd.HTTPAddress(), h.srv.Port())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := client.HTTP(t).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int64(2), h.proto.Load())
}
