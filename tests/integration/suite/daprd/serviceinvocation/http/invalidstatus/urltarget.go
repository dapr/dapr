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

package invalidstatus

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(urltarget))
}

// urltarget ensures a server invoked by URL cannot stop daprd by answering
// with a status code that cannot be written to a response.
type urltarget struct {
	daprd *daprd.Daprd
	lis   net.Listener
}

func (u *urltarget) Setup(t *testing.T) []framework.Option {
	var err error
	u.lis, err = net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	t.Cleanup(func() { u.lis.Close() })

	// net/http refuses to write this status, so the server speaks HTTP by hand.
	go func() {
		for {
			conn, aerr := u.lis.Accept()
			if aerr != nil {
				return
			}
			go func() {
				defer conn.Close()
				buf := make([]byte, 4096)
				if _, rerr := conn.Read(buf); rerr != nil {
					return
				}
				_, _ = conn.Write([]byte("HTTP/1.1 099 Out Of Range\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
			}()
		}
	}()

	u.daprd = daprd.New(t)

	return []framework.Option{
		framework.WithProcesses(u.daprd),
	}
}

func (u *urltarget) Run(t *testing.T, ctx context.Context) {
	u.daprd.WaitUntilRunning(t, ctx)

	url := fmt.Sprintf("http://%s/v1.0/invoke/http://%s/method/orders", u.daprd.HTTPAddress(), u.lis.Addr())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := client.HTTP(t).Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, string(body))
	require.Contains(t, string(body), "invalid status code: 99")

	u.daprd.HTTPGet2xx(t, ctx, "/v1.0/healthz")
}
