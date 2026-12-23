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

	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/grpc/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(topicevent))
}

// topicevent ensures an app cannot use the gRPC proxy to deliver a topic event
// to another app: the event would reach it without having been published to
// any pub/sub component.
type topicevent struct {
	caller *daprd.Daprd
	target *daprd.Daprd
	called atomic.Int64
}

func (e *topicevent) Setup(t *testing.T) []framework.Option {
	srv := app.New(t,
		app.WithOnTopicEventFn(func(context.Context, *rtv1.TopicEventRequest) (*rtv1.TopicEventResponse, error) {
			e.called.Add(1)
			return new(rtv1.TopicEventResponse), nil
		}),
	)

	e.caller = daprd.New(t)
	e.target = daprd.New(t,
		daprd.WithAppProtocol("grpc"),
		daprd.WithAppPort(srv.Port(t)),
	)

	return []framework.Option{
		framework.WithProcesses(srv, e.caller, e.target),
	}
}

func (e *topicevent) Run(t *testing.T, ctx context.Context) {
	e.caller.WaitUntilRunning(t, ctx)
	e.target.WaitUntilRunning(t, ctx)

	pctx := metadata.AppendToOutgoingContext(ctx, "dapr-app-id", e.target.AppID())
	client := rtv1.NewAppCallbackClient(e.caller.GRPCConn(t, ctx))

	_, err := client.OnTopicEvent(pctx, &rtv1.TopicEventRequest{
		PubsubName: "orders",
		Topic:      "paid",
		Data:       []byte(`{"order":"1"}`),
	})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	assert.Contains(t, status.Convert(err).Message(), "app callback API")
	assert.Zero(t, e.called.Load())
}
