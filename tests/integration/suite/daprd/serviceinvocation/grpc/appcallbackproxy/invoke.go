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

package appcallbackproxy

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/grpc/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(invoke))
}

// invoke ensures an app cannot use the gRPC proxy to call OnInvoke on another
// app directly: the access policy of that app is evaluated on the method named
// in a service invocation, which a raw OnInvoke call carries in its body.
type invoke struct {
	caller *daprd.Daprd
	target *daprd.Daprd
	called atomic.Int64
}

func (i *invoke) Setup(t *testing.T) []framework.Option {
	srv := app.New(t,
		app.WithOnInvokeFn(func(context.Context, *commonv1.InvokeRequest) (*commonv1.InvokeResponse, error) {
			i.called.Add(1)
			return new(commonv1.InvokeResponse), nil
		}),
	)

	i.caller = daprd.New(t)
	i.target = daprd.New(t,
		daprd.WithAppProtocol("grpc"),
		daprd.WithAppPort(srv.Port(t)),
	)

	return []framework.Option{
		framework.WithProcesses(srv, i.caller, i.target),
	}
}

func (i *invoke) Run(t *testing.T, ctx context.Context) {
	i.caller.WaitUntilRunning(t, ctx)
	i.target.WaitUntilRunning(t, ctx)

	pctx := metadata.AppendToOutgoingContext(ctx, "dapr-app-id", i.target.AppID())
	client := rtv1.NewAppCallbackClient(i.caller.GRPCConn(t, ctx))

	_, err := client.OnInvoke(pctx, &commonv1.InvokeRequest{Method: "admin"})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	assert.Contains(t, status.Convert(err).Message(), "app callback API")
	assert.Zero(t, i.called.Load())
}
