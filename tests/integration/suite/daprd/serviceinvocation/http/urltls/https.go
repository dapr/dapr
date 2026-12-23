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

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/suite"
	cryptotest "github.com/dapr/kit/crypto/test"
)

func init() {
	suite.Register(new(https))
}

// https ensures that with app protocol https, where daprd does not verify the
// local app's certificate, a server invoked by https:// URL still has its
// certificate verified.
type https struct {
	daprd  *daprd.Daprd
	srv    *prochttp.HTTP
	called atomic.Int64
}

func (h *https) Setup(t *testing.T) []framework.Option {
	// Signed by a CA daprd does not trust.
	certs := cryptotest.GenPKI(t, cryptotest.PKIOptions{LeafDNS: "localhost"})

	h.srv = prochttp.New(t,
		prochttp.WithHandlerFunc("/orders", func(http.ResponseWriter, *http.Request) {
			h.called.Add(1)
		}),
		prochttp.WithTLS(t, certs.LeafCertPEM, certs.LeafPKPEM),
	)

	h.daprd = daprd.New(t, daprd.WithAppProtocol("https"))

	return []framework.Option{
		framework.WithProcesses(h.srv, h.daprd),
	}
}

func (h *https) Run(t *testing.T, ctx context.Context) {
	h.daprd.WaitUntilRunning(t, ctx)

	url := fmt.Sprintf("http://%s/v1.0/invoke/https://localhost:%d/method/orders", h.daprd.HTTPAddress(), h.srv.Port())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := client.HTTP(t).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Zero(t, h.called.Load())
}
