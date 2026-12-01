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
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(h2c))
}

// h2c ensures that with app protocol h2c, where daprd talks cleartext HTTP/2
// to the local app, a request to an https:// URL still starts a TLS handshake.
type h2c struct {
	daprd *daprd.Daprd
	lis   net.Listener
	first chan byte
}

func (h *h2c) Setup(t *testing.T) []framework.Option {
	var err error
	h.lis, err = net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	t.Cleanup(func() { h.lis.Close() })

	// Records the first byte daprd sends, then hangs up.
	h.first = make(chan byte, 1)
	go func() {
		conn, aerr := h.lis.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 1)
		if _, rerr := conn.Read(buf); rerr == nil {
			h.first <- buf[0]
		}
	}()

	h.daprd = daprd.New(t, daprd.WithAppProtocol("h2c"))

	return []framework.Option{
		framework.WithProcesses(h.daprd),
	}
}

func (h *h2c) Run(t *testing.T, ctx context.Context) {
	h.daprd.WaitUntilRunning(t, ctx)

	url := fmt.Sprintf("http://%s/v1.0/invoke/https://%s/method/orders", h.daprd.HTTPAddress(), h.lis.Addr())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := client.HTTP(t).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	select {
	case b := <-h.first:
		// 0x16 is a TLS handshake record. Cleartext HTTP/2 starts with 'P'.
		assert.Equal(t, byte(0x16), b)
	case <-ctx.Done():
		require.Fail(t, "daprd did not connect to the URL target")
	}
}
