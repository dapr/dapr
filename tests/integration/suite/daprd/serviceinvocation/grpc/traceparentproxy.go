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
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc/metadata"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/grpc/app"
	testpb "github.com/dapr/dapr/tests/integration/framework/process/grpc/app/proto"
	"github.com/dapr/dapr/tests/integration/framework/process/otel"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(traceparentproxy))
}

// traceparentproxy is a regression test for #10563: on a proxied gRPC service
// invocation, when the caller provides a traceparent, the callee app must receive
// exactly one traceparent (the current span) rather than the forwarded caller
// value plus Dapr's own appended one (which downstream W3C propagators comma-join
// and reject).
type traceparentproxy struct {
	daprd1    *daprd.Daprd
	daprd2    *daprd.Daprd
	collector *otel.Collector
	ch        chan metadata.MD
}

func (p *traceparentproxy) Setup(t *testing.T) []framework.Option {
	p.ch = make(chan metadata.MD, 1)
	p.collector = otel.New(t)

	srv := app.New(t,
		app.WithPingFn(func(ctx context.Context, _ *testpb.PingRequest) (*testpb.PingResponse, error) {
			md, _ := metadata.FromIncomingContext(ctx)
			p.ch <- md
			return new(testpb.PingResponse), nil
		}),
	)

	p.daprd1 = daprd.New(t,
		daprd.WithAppID("app1"),
		daprd.WithAppProtocol("grpc"),
		p.collector.GRPCDaprdConfiguration(t),
	)
	p.daprd2 = daprd.New(t,
		daprd.WithAppProtocol("grpc"),
		daprd.WithAppPort(srv.Port(t)),
		p.collector.GRPCDaprdConfiguration(t),
	)

	return []framework.Option{
		framework.WithProcesses(srv, p.collector, p.daprd1, p.daprd2),
	}
}

func (p *traceparentproxy) Run(t *testing.T, ctx context.Context) {
	p.collector.WaitUntilRunning(t, ctx)
	p.daprd1.WaitUntilRunning(t, ctx)
	p.daprd2.WaitUntilRunning(t, ctx)

	const callerTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const callerSpanID = "00f067aa0ba902b7"
	callerTraceparent := "00-" + callerTraceID + "-" + callerSpanID + "-01"

	assertTraceparent := func(t *testing.T, md metadata.MD) {
		t.Helper()
		tps := md.Get("traceparent")
		require.Len(t, tps, 1,
			"callee should receive exactly one traceparent, not the forwarded value plus Dapr's appended one (#10563)")
		parts := strings.Split(tps[0], "-")
		require.Len(t, parts, 4)
		assert.Equal(t, callerTraceID, parts[1], "callee should preserve the caller trace ID")
		assert.NotEqual(t, callerSpanID, parts[2], "callee should receive a new span ID from the callee sidecar")

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			span := findSpan(p.collector, callerTraceID, parts[2])
			if assert.NotNil(c, span, "no exported span matched the traceparent the app received") {
				assert.Equal(c, tracepb.Span_SPAN_KIND_SERVER, span.GetKind(), "app should be parented by callee sidecar SERVER span")
			}
		}, 20*time.Second, 50*time.Millisecond)
	}

	// Remote proxy -> local app path (daprd1 -> daprd2 -> app2).
	client := testpb.NewTestServiceClient(p.daprd1.GRPCConn(t, ctx))
	remoteCtx := metadata.AppendToOutgoingContext(ctx,
		"dapr-app-id", p.daprd2.AppID(),
		"traceparent", callerTraceparent,
	)
	_, err := client.Ping(remoteCtx, new(testpb.PingRequest))
	require.NoError(t, err)

	select {
	case md := <-p.ch:
		t.Logf("remote->local callee received %d traceparent header(s): %v", len(md.Get("traceparent")), md.Get("traceparent"))
		assertTraceparent(t, md)
	case <-time.After(10 * time.Second):
		require.Fail(t, "timed out waiting for remote->local metadata")
	}

	// Direct local proxy path (app2 -> daprd2 -> app2, isLocal == true).
	localClient := testpb.NewTestServiceClient(p.daprd2.GRPCConn(t, ctx))
	localCtx := metadata.AppendToOutgoingContext(ctx,
		"dapr-app-id", p.daprd2.AppID(),
		"traceparent", callerTraceparent,
	)
	_, err = localClient.Ping(localCtx, new(testpb.PingRequest))
	require.NoError(t, err)

	select {
	case md := <-p.ch:
		t.Logf("local callee received %d traceparent header(s): %v", len(md.Get("traceparent")), md.Get("traceparent"))
		assertTraceparent(t, md)
	case <-time.After(10 * time.Second):
		require.Fail(t, "timed out waiting for local metadata")
	}
}

// findSpan returns the exported span with the given trace and span id, or nil.
func findSpan(collector *otel.Collector, traceID, spanID string) *tracepb.Span {
	for _, resourceSpans := range collector.GetSpans() {
		for _, scopeSpans := range resourceSpans.GetScopeSpans() {
			for _, span := range scopeSpans.GetSpans() {
				if hex.EncodeToString(span.GetTraceId()) == traceID &&
					hex.EncodeToString(span.GetSpanId()) == spanID {
					return span
				}
			}
		}
	}

	return nil
}
