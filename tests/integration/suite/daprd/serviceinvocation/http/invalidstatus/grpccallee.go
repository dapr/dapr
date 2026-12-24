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
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/grpc/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(grpccallee))
}

// grpccallee ensures a gRPC app failing an invocation with a status code over
// 999 gets its HTTP caller an error response, not a dropped connection.
type grpccallee struct {
	caller *daprd.Daprd
	callee *daprd.Daprd
}

func (g *grpccallee) Setup(t *testing.T) []framework.Option {
	srv := app.New(t,
		app.WithOnInvokeFn(func(context.Context, *commonv1.InvokeRequest) (*commonv1.InvokeResponse, error) {
			return nil, status.Error(codes.Code(1000), "out of range")
		}),
	)

	g.caller = daprd.New(t)
	g.callee = daprd.New(t,
		daprd.WithAppProtocol("grpc"),
		daprd.WithAppPort(srv.Port(t)),
	)

	return []framework.Option{
		framework.WithProcesses(srv, g.caller, g.callee),
	}
}

func (g *grpccallee) Run(t *testing.T, ctx context.Context) {
	g.caller.WaitUntilRunning(t, ctx)
	g.callee.WaitUntilRunning(t, ctx)

	url := fmt.Sprintf("http://%s/v1.0/invoke/%s/method/orders", g.caller.HTTPAddress(), g.callee.AppID())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	require.NoError(t, err)
	resp, err := client.HTTP(t).Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, string(body))
	require.Contains(t, string(body), "invalid status code: 1000")

	g.caller.HTTPGet2xx(t, ctx, "/v1.0/healthz")
}
