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

package statuslabel

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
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

// invoke verifies that status codes chosen by an invoked gRPC app which
// gRPC does not define share one metric label value, instead of adding a time
// series per code to the sidecars on the path.
type invoke struct {
	caller *daprd.Daprd
	callee *daprd.Daprd
	calls  atomic.Int32
}

// The first call fails with a defined code, every later one with an undefined
// code not used before. The undefined codes sit between the gRPC and the HTTP
// status code ranges.
const (
	undefinedBase  = 40
	undefinedCalls = 5
)

func (s *invoke) Setup(t *testing.T) []framework.Option {
	srv := app.New(t,
		app.WithOnInvokeFn(func(context.Context, *commonv1.InvokeRequest) (*commonv1.InvokeResponse, error) {
			if n := s.calls.Add(1); n > 1 {
				//nolint:gosec
				return nil, status.Error(codes.Code(undefinedBase+uint32(n-1)), "failed")
			}
			return nil, status.Error(codes.Internal, "failed")
		}),
	)

	s.callee = daprd.New(t,
		daprd.WithAppProtocol("grpc"),
		daprd.WithAppPort(srv.Port(t)),
	)
	s.caller = daprd.New(t)

	return []framework.Option{
		framework.WithProcesses(srv, s.callee, s.caller),
	}
}

func (s *invoke) Run(t *testing.T, ctx context.Context) {
	s.caller.WaitUntilRunning(t, ctx)
	s.callee.WaitUntilRunning(t, ctx)

	client := s.caller.GRPCClient(t, ctx)
	for range 1 + undefinedCalls {
		_, err := client.InvokeService(ctx, &rtv1.InvokeServiceRequest{
			Id: s.callee.AppID(),
			Message: &commonv1.InvokeRequest{
				Method:        "hello",
				HttpExtension: &commonv1.HTTPExtension{Verb: commonv1.HTTPExtension_POST},
			},
		})
		require.Error(t, err)
	}
	require.Equal(t, int32(1+undefinedCalls), s.calls.Load())

	const resRecv = "dapr_runtime_service_invocation_res_recv_total"

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		metrics := s.caller.Metrics(c, ctx)
		assert.InDelta(c, 1.0, metrics.SumWithLabels(resRecv, "status:13"), 0)
		assert.InDelta(c, float64(undefinedCalls), metrics.SumWithLabels(resRecv, "status:invalid"), 0)
	}, time.Second*10, time.Millisecond*10)

	for _, d := range []*daprd.Daprd{s.caller, s.callee} {
		var series []string
		for name := range d.Metrics(t, ctx).All() {
			if strings.Contains(name, "status:4") || strings.Contains(name, "Code(4") {
				series = append(series, name)
			}
		}
		assert.Empty(t, series, "app %s has series for undefined status codes", d.AppID())
	}

	// The callee recorded one series for all undefined codes its app returned.
	var undefined float64
	for name, v := range s.callee.Metrics(t, ctx).All() {
		if strings.HasPrefix(name, "dapr_grpc_io_client_completed_rpcs|") && strings.HasSuffix(name, "|grpc_client_status:Unknown") {
			undefined += v
		}
	}
	assert.InDelta(t, float64(undefinedCalls), undefined, 0)
}
