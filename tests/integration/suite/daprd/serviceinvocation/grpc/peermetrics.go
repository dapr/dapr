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
	"strconv"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/dapr/dapr/pkg/healthz"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/grpc/app"
	testpb "github.com/dapr/dapr/tests/integration/framework/process/grpc/app/proto"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(peermetrics))
}

// peermetrics asserts that a peer on the internal gRPC port cannot label the
// service invocation metrics of the receiving daprd with a dapr-app-id value
// of its choosing: those metrics describe calls made by the local app and
// every distinct label value is a set of time series kept for the life of
// the process.
type peermetrics struct {
	sentry *sentry.Sentry
	daprd  *daprd.Daprd
}

func (p *peermetrics) Setup(t *testing.T) []framework.Option {
	srv := app.New(t,
		app.WithPingFn(func(context.Context, *testpb.PingRequest) (*testpb.PingResponse, error) {
			return new(testpb.PingResponse), nil
		}),
	)

	p.sentry = sentry.New(t)
	p.daprd = daprd.New(t,
		daprd.WithSentry(t, p.sentry),
		daprd.WithAppProtocol("grpc"),
		daprd.WithAppPort(srv.Port(t)),
	)

	return []framework.Option{
		framework.WithProcesses(srv, p.sentry, p.daprd),
	}
}

func (p *peermetrics) Run(t *testing.T, ctx context.Context) {
	p.sentry.WaitUntilRunning(t, ctx)
	p.daprd.WaitUntilRunning(t, ctx)

	const (
		peerAppID = "peermetrics-peer"
		calls     = 20
	)

	sctx, cancel := context.WithCancel(ctx)
	secProv, err := security.New(sctx, security.Options{
		SentryAddress:           p.sentry.Address(),
		ControlPlaneTrustDomain: "localhost",
		ControlPlaneNamespace:   "default",
		TrustAnchors:            p.sentry.CABundle().X509.TrustAnchors,
		AppID:                   peerAppID,
		MTLSEnabled:             true,
		Healthz:                 healthz.New(),
	})
	require.NoError(t, err)
	secErr := make(chan error, 1)
	go func() { secErr <- secProv.Run(sctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case runErr := <-secErr:
			require.NoError(t, runErr)
		case <-time.After(5 * time.Second):
			assert.Fail(t, "timed out waiting for security provider to stop")
		}
	})
	sec, err := secProv.Handler(sctx)
	require.NoError(t, err)

	calleeID, err := spiffeid.FromSegments(spiffeid.RequireTrustDomainFromString("public"), "ns", p.daprd.Namespace(), p.daprd.AppID())
	require.NoError(t, err)
	conn, err := grpc.NewClient(p.daprd.InternalGRPCAddress(), sec.GRPCDialOptionMTLS(calleeID))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	// dapr-callee-app-id routes the call to the app; dapr-app-id is whatever
	// the peer wants it to be, and a new value on every call.
	peer := testpb.NewTestServiceClient(conn)
	var peerCalls errgroup.Group
	for i := range calls {
		peerCalls.Go(func() error {
			pctx := metadata.AppendToOutgoingContext(ctx,
				"dapr-callee-app-id", p.daprd.AppID(),
				"dapr-app-id", "peermetrics-made-up-"+strconv.Itoa(i),
			)
			_, perr := peer.Ping(pctx, new(testpb.PingRequest))
			return perr
		})
	}
	require.NoError(t, peerCalls.Wait())

	// The same call from the local app through its own daprd is the
	// outbound side and is counted, labelled with the app it called.
	self := testpb.NewTestServiceClient(p.daprd.GRPCConn(t, ctx))
	pctx := metadata.AppendToOutgoingContext(ctx, "dapr-app-id", p.daprd.AppID())
	_, err = self.Ping(pctx, new(testpb.PingRequest))
	require.NoError(t, err)

	metrics := p.daprd.Metrics(t, ctx)
	assert.Empty(t, metrics.MatchMetric("dapr_runtime_service_invocation_req_sent_total", "peermetrics-made-up-"))
	assert.Empty(t, metrics.MatchMetric("dapr_runtime_service_invocation_res_recv_total", "peermetrics-made-up-"))
	assert.Empty(t, metrics.MatchMetric("dapr_runtime_service_invocation_res_recv_latency_ms", "peermetrics-made-up-"))
	assert.Len(t, metrics.MatchMetric("dapr_runtime_service_invocation_req_sent_total"), 1)
	assert.InDelta(t, 1, metrics.SumWithLabels("dapr_runtime_service_invocation_req_sent_total", "dst_app_id:"+p.daprd.AppID()), 0)
	assert.InDelta(t, 1, metrics.SumWithLabels("dapr_runtime_service_invocation_res_recv_total", "src_app_id:"+p.daprd.AppID()), 0)
}
