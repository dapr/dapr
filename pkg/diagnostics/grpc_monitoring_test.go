/*
Copyright 2022 The Dapr Authors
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

package diagnostics

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opencensus.io/stats/view"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcMetadata "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/pkg/api/grpc/metadata"
	"github.com/dapr/dapr/pkg/config"
)

type fakeProxyStream struct {
	appID string
}

func (f *fakeProxyStream) Context() context.Context {
	if f.appID == "" {
		return context.Background()
	}

	ctx := context.Background()
	ctx = grpcMetadata.NewIncomingContext(ctx, grpcMetadata.New(map[string]string{"dapr-app-id": f.appID}))
	ctx, _ = metadata.SetMetadataInTapHandle(ctx, nil)
	return ctx
}

func (f *fakeProxyStream) SetHeader(grpcMetadata.MD) error {
	return nil
}

func (f *fakeProxyStream) SendHeader(grpcMetadata.MD) error {
	return nil
}

func (f *fakeProxyStream) SetTrailer(grpcMetadata.MD) {
}

func (f *fakeProxyStream) SendMsg(m interface{}) error {
	return nil
}

func (f *fakeProxyStream) RecvMsg(m interface{}) error {
	return nil
}

func TestStreamingServerInterceptor(t *testing.T) {
	t.Run("not a proxy request, do not run pipeline", func(t *testing.T) {
		m := newGRPCMetrics()
		meter := view.NewMeter()
		meter.Start()
		t.Cleanup(func() {
			meter.Stop()
		})
		require.NoError(t, m.Init(meter, "test", config.LoadDefaultConfiguration().GetMetricsSpec().GetLatencyDistribution(log)))

		i := m.StreamingServerInterceptor()
		s := &fakeProxyStream{}
		f := func(srv interface{}, stream grpc.ServerStream) error {
			return nil
		}

		err := i(nil, s, &grpc.StreamServerInfo{}, f)
		require.NoError(t, err)

		rows, err := meter.RetrieveData("grpc.io/server/completed_rpcs")
		require.NoError(t, err)
		assert.Empty(t, rows)

		rowsLatency, err := meter.RetrieveData("grpc.io/server/server_latency")
		require.NoError(t, err)
		assert.Empty(t, rowsLatency)
	})

	t.Run("proxy request, run pipeline", func(t *testing.T) {
		m := newGRPCMetrics()
		meter := view.NewMeter()
		meter.Start()
		t.Cleanup(func() {
			meter.Stop()
		})
		require.NoError(t, m.Init(meter, "test", config.LoadDefaultConfiguration().GetMetricsSpec().GetLatencyDistribution(log)))

		i := m.StreamingServerInterceptor()
		s := &fakeProxyStream{
			appID: "test",
		}
		f := func(srv interface{}, stream grpc.ServerStream) error {
			return nil
		}

		err := i(nil, s, &grpc.StreamServerInfo{FullMethod: "/appv1.Test"}, f)
		require.NoError(t, err)

		rows, err := meter.RetrieveData("grpc.io/server/completed_rpcs")
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, "app_id", rows[0].Tags[0].Key.Name())
		assert.Equal(t, "grpc_server_method", rows[0].Tags[1].Key.Name())
		assert.Equal(t, "grpc_server_status", rows[0].Tags[2].Key.Name())

		rows, err = meter.RetrieveData("grpc.io/server/server_latency")
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, "app_id", rows[0].Tags[0].Key.Name())
		assert.Equal(t, "grpc_server_method", rows[0].Tags[1].Key.Name())
		assert.Equal(t, "grpc_server_status", rows[0].Tags[2].Key.Name())
	})

	t.Run("proxy request, undefined codes share the Unknown status", func(t *testing.T) {
		m := newGRPCMetrics()
		meter := view.NewMeter()
		meter.Start()
		t.Cleanup(func() {
			meter.Stop()
		})
		require.NoError(t, m.Init(meter, "test", config.LoadDefaultConfiguration().GetMetricsSpec().GetLatencyDistribution(log)))

		i := m.StreamingServerInterceptor()
		s := &fakeProxyStream{
			appID: "test",
		}
		for code := range codes.Code(20) {
			f := func(srv any, stream grpc.ServerStream) error {
				return status.Error(1000+code, "failed")
			}
			require.Error(t, i(nil, s, &grpc.StreamServerInfo{FullMethod: "/appv1.Test"}, f))
		}

		rows, err := meter.RetrieveData("grpc.io/server/completed_rpcs")
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, codes.Unknown.String(), rows[0].Tags[2].Value)
	})
}

func TestStreamingClientInterceptor(t *testing.T) {
	t.Run("not a proxy request, do not run pipeline", func(t *testing.T) {
		m := newGRPCMetrics()
		meter := view.NewMeter()
		meter.Start()
		t.Cleanup(func() {
			meter.Stop()
		})
		require.NoError(t, m.Init(meter, "test", config.LoadDefaultConfiguration().GetMetricsSpec().GetLatencyDistribution(log)))

		i := m.StreamingClientInterceptor()
		s := &fakeProxyStream{}
		f := func(srv interface{}, stream grpc.ServerStream) error {
			return nil
		}

		err := i(nil, s, &grpc.StreamServerInfo{}, f)
		require.NoError(t, err)

		rows, err := meter.RetrieveData("grpc.io/client/completed_rpcs")
		require.NoError(t, err)
		assert.Empty(t, rows)

		rowsLatency, err := meter.RetrieveData("grpc.io/client/roundtrip_latency")
		require.NoError(t, err)
		assert.Empty(t, rowsLatency)
	})

	t.Run("proxy request, run pipeline", func(t *testing.T) {
		m := newGRPCMetrics()
		meter := view.NewMeter()
		meter.Start()
		t.Cleanup(func() {
			meter.Stop()
		})
		require.NoError(t, m.Init(meter, "test", config.LoadDefaultConfiguration().GetMetricsSpec().GetLatencyDistribution(log)))

		i := m.StreamingClientInterceptor()
		s := &fakeProxyStream{
			appID: "test",
		}
		f := func(srv interface{}, stream grpc.ServerStream) error {
			return nil
		}

		err := i(nil, s, &grpc.StreamServerInfo{FullMethod: "/appv1.Test"}, f)
		require.NoError(t, err)

		rows, err := meter.RetrieveData("grpc.io/client/completed_rpcs")
		require.NoError(t, err)
		assert.Len(t, rows, 1)
		assert.Equal(t, "app_id", rows[0].Tags[0].Key.Name())
		assert.Equal(t, "grpc_client_method", rows[0].Tags[1].Key.Name())
		assert.Equal(t, "grpc_client_status", rows[0].Tags[2].Key.Name())

		rowsLatency, err := meter.RetrieveData("grpc.io/client/roundtrip_latency")
		require.NoError(t, err)
		assert.Len(t, rowsLatency, 1)
		assert.Equal(t, "app_id", rows[0].Tags[0].Key.Name())
		assert.Equal(t, "grpc_client_method", rows[0].Tags[1].Key.Name())
		assert.Equal(t, "grpc_client_status", rows[0].Tags[2].Key.Name())
	})
}

func TestGRPCStatusLabel(t *testing.T) {
	tests := map[string]struct {
		err error
		exp string
	}{
		"nil is OK":                   {nil, "OK"},
		"defined code":                {status.Error(codes.Internal, "x"), "Internal"},
		"last defined code":           {status.Error(codes.Unauthenticated, "x"), "Unauthenticated"},
		"first undefined code":        {status.Error(codes.Unauthenticated+1, "x"), "Unknown"},
		"large undefined code":        {status.Error(codes.Code(7770001), "x"), "Unknown"},
		"error without a gRPC status": {errors.New("x"), "Unknown"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.exp, GRPCStatusLabel(test.err))
		})
	}
}
