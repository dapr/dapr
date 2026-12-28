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

package metadata

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(hostGRPCStreamAllowedOnHTTPWithoutActors))
}

// hostGRPCStreamAllowedOnHTTPWithoutActors verifies that when daprd has an
// HTTP app channel whose /dapr/config advertises no actor types, the app can
// open SubscribeActorEventsAlpha1 to host actors over the callback stream and
// handle actor invocations.
type hostGRPCStreamAllowedOnHTTPWithoutActors struct {
	daprd *daprd.Daprd
	place *placement.Placement
}

func (m *hostGRPCStreamAllowedOnHTTPWithoutActors) Setup(t *testing.T) []framework.Option {
	handler := http.NewServeMux()
	handler.HandleFunc("/dapr/config", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{}`))
	})
	handler.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`OK`))
	})

	srv := prochttp.New(t, prochttp.WithHandler(handler))
	m.place = placement.New(t)
	m.daprd = daprd.New(t,
		daprd.WithInMemoryActorStateStore("mystore"),
		daprd.WithPlacementAddresses(m.place.Address()),
		daprd.WithAppProtocol("http"),
		daprd.WithAppPort(srv.Port()),
		daprd.WithLogLevel("info"),
	)

	return []framework.Option{
		framework.WithProcesses(m.place, srv, m.daprd),
	}
}

func (m *hostGRPCStreamAllowedOnHTTPWithoutActors) Run(t *testing.T, ctx context.Context) {
	m.place.WaitUntilRunning(t, ctx)
	m.daprd.WaitUntilRunning(t, ctx)

	conn, err := grpc.NewClient(m.daprd.GRPCAddress(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	client := rtv1.NewDaprClient(conn)

	stream, err := client.SubscribeActorEventsAlpha1(ctx)
	require.NoError(t, err)

	require.NoError(t, stream.Send(&rtv1.SubscribeActorEventsRequestAlpha1{
		RequestType: &rtv1.SubscribeActorEventsRequestAlpha1_InitialRequest{
			InitialRequest: &rtv1.SubscribeActorEventsRequestInitialAlpha1{
				Entities: []string{"streamActor"},
			},
		},
	}))

	initResp, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, initResp.GetInitialResponse())

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		res := m.daprd.GetMetadata(c, ctx)
		assert.True(c, res.ActorRuntime.HostReady)
		assert.ElementsMatch(c, []*daprd.MetadataActorRuntimeActiveActor{
			{Type: "streamActor"},
		}, res.ActorRuntime.ActiveActors)
	}, 10*time.Second, 50*time.Millisecond)

	errCh := make(chan error, 1)
	go func() {
		for {
			msg, recvErr := stream.Recv()
			if recvErr != nil {
				errCh <- recvErr
				return
			}
			if inv := msg.GetInvokeRequest(); inv != nil {
				sendErr := stream.Send(&rtv1.SubscribeActorEventsRequestAlpha1{
					RequestType: &rtv1.SubscribeActorEventsRequestAlpha1_InvokeResponse{
						InvokeResponse: &rtv1.SubscribeActorEventsRequestInvokeResponseAlpha1{
							Id:   inv.GetId(),
							Data: []byte("pong"),
						},
					},
				})
				if sendErr != nil {
					errCh <- sendErr
					return
				}
			}
		}
	}()

	var resp *rtv1.InvokeActorResponse
	require.Eventually(t, func() bool {
		var invokeErr error
		resp, invokeErr = client.InvokeActor(ctx, &rtv1.InvokeActorRequest{
			ActorType: "streamActor",
			ActorId:   "id-1",
			Method:    "ping",
		})
		return invokeErr == nil
	}, 10*time.Second, 100*time.Millisecond)

	assert.Equal(t, []byte("pong"), resp.GetData())
}
