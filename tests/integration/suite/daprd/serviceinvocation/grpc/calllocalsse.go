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

package grpc

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/anypb"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(calllocalsse))
}

// calllocalsse ensures a unary CallLocal carrying `Accept: text/event-stream`
// is answered from the HTTP app like any other request, rather than crashing
// the sidecar on the nil response the app channel used to hand back.
type calllocalsse struct {
	daprd *daprd.Daprd
}

func (c *calllocalsse) Setup(t *testing.T) []framework.Option {
	srv := app.New(t,
		app.WithHandlerFunc("/hello", func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte("hi"))
		}),
	)
	c.daprd = daprd.New(t, daprd.WithAppPort(srv.Port()))

	return []framework.Option{
		framework.WithProcesses(srv, c.daprd),
	}
}

func (c *calllocalsse) Run(t *testing.T, ctx context.Context) {
	c.daprd.WaitUntilRunning(t, ctx)

	conn, err := grpc.NewClient(c.daprd.InternalGRPCAddress(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	client := internalv1pb.NewServiceInvocationClient(conn)

	req := &internalv1pb.InternalInvokeRequest{
		Ver: internalv1pb.APIVersion_V1,
		Message: &commonv1.InvokeRequest{
			Method:        "hello",
			Data:          new(anypb.Any),
			HttpExtension: &commonv1.HTTPExtension{Verb: commonv1.HTTPExtension_GET},
		},
		Metadata: map[string]*internalv1pb.ListStringValue{
			"Accept": {Values: []string{"text/event-stream"}},
		},
	}

	resp, err := client.CallLocal(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, int32(http.StatusOK), resp.GetStatus().GetCode())
	assert.Equal(t, "hi", string(resp.GetMessage().GetData().GetValue()))

	// The sidecar must still be serving afterwards.
	req.Metadata = nil
	resp, err = client.CallLocal(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, int32(http.StatusOK), resp.GetStatus().GetCode())
	assert.Equal(t, "hi", string(resp.GetMessage().GetData().GetValue()))
}
