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

package binding

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	v1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dapr/components-contrib/bindings"
	"github.com/dapr/dapr/pkg/api/grpc/manager"
	commonapi "github.com/dapr/dapr/pkg/apis/common"
	componentsV1alpha1 "github.com/dapr/dapr/pkg/apis/components/v1alpha1"
	channelt "github.com/dapr/dapr/pkg/channel/testing"
	"github.com/dapr/dapr/pkg/config"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	"github.com/dapr/dapr/pkg/healthz"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	"github.com/dapr/dapr/pkg/modes"
	runtimev1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/channels"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	"github.com/dapr/dapr/pkg/runtime/meta"
	rtmock "github.com/dapr/dapr/pkg/runtime/mock"
	"github.com/dapr/dapr/pkg/runtime/registry"
	"github.com/dapr/dapr/pkg/security"
	daprt "github.com/dapr/dapr/pkg/testing"
	testinggrpc "github.com/dapr/dapr/pkg/testing/grpc"
	"github.com/dapr/kit/crypto/spiffe"
	"github.com/dapr/kit/logger"
)

func TestIsBindingOfExplicitDirection(t *testing.T) {
	t.Run("no direction in metadata input binding", func(t *testing.T) {
		m := map[string]string{}
		r := isBindingOfExplicitDirection("input", m)

		assert.False(t, r)
	})

	t.Run("no direction in metadata output binding", func(t *testing.T) {
		m := map[string]string{}
		r := isBindingOfExplicitDirection("input", m)

		assert.False(t, r)
	})

	t.Run("direction is input binding", func(t *testing.T) {
		m := map[string]string{
			"direction": "input",
		}
		r := isBindingOfExplicitDirection("input", m)

		assert.True(t, r)
	})

	t.Run("direction is output binding", func(t *testing.T) {
		m := map[string]string{
			"direction": "output",
		}
		r := isBindingOfExplicitDirection("output", m)

		assert.True(t, r)
	})

	t.Run("direction is not output binding", func(t *testing.T) {
		m := map[string]string{
			"direction": "input",
		}
		r := isBindingOfExplicitDirection("output", m)

		assert.False(t, r)
	})

	t.Run("direction is not input binding", func(t *testing.T) {
		m := map[string]string{
			"direction": "output",
		}
		r := isBindingOfExplicitDirection("input", m)

		assert.False(t, r)
	})

	t.Run("direction is both input and output binding", func(t *testing.T) {
		m := map[string]string{
			"direction": "output, input",
		}

		r := isBindingOfExplicitDirection("input", m)
		assert.True(t, r)

		r2 := isBindingOfExplicitDirection("output", m)

		assert.True(t, r2)
	})
}

func TestStartReadingFromBindings(t *testing.T) {
	t.Run("OPTIONS request when direction is not specified", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		mockAppChannel.On("InvokeMethod", mock.Anything, mock.Anything).Return(invokev1.NewInvokeMethodResponse(200, "OK", nil), nil)

		m := &rtmock.Binding{}

		b.compStore.AddInputBinding("test", m)
		err := b.StartReadingFromBindings(t.Context())

		require.NoError(t, err)
		assert.True(t, mockAppChannel.AssertCalled(t, "InvokeMethod", mock.Anything, mock.Anything))
	})

	t.Run("No OPTIONS request when direction is specified", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		mockAppChannel.On("InvokeMethod", mock.Anything, mock.Anything).Return(invokev1.NewInvokeMethodResponse(200, "OK", nil), nil)

		m := &rtmock.Binding{
			Metadata: map[string]string{
				"direction": "input",
			},
		}

		b.compStore.AddInputBinding("test", m)
		require.NoError(t, b.compStore.AddPendingComponentForCommit(componentsV1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test",
			},
			Spec: componentsV1alpha1.ComponentSpec{
				Type: "bindings.test",
				Metadata: []commonapi.NameValuePair{
					{
						Name: "direction",
						Value: commonapi.DynamicValue{
							JSON: v1.JSON{Raw: []byte("input")},
						},
					},
				},
			},
		}))
		require.NoError(t, b.compStore.CommitPendingComponent())
		err := b.StartReadingFromBindings(t.Context())
		require.NoError(t, err)
		assert.True(t, mockAppChannel.AssertCalled(t, "InvokeMethod", mock.Anything, mock.Anything))
	})
}

func TestBindingOptionsTimeout(t *testing.T) {
	t.Run("zero value falls back to default timeout", func(t *testing.T) {
		b := New(Options{
			IsHTTP:                   true,
			Resiliency:               resiliency.New(log),
			ComponentStore:           compstore.New(),
			Meta:                     meta.New(meta.Options{}),
			AppBindingOptionsTimeout: 0, // should use config.DefaultAppBindingOptionsTimeout
		})
		assert.Equal(t, config.DefaultAppBindingOptionsTimeout, b.appBindingOptionsTimeout)
	})

	t.Run("custom timeout is stored and respected", func(t *testing.T) {
		customTimeout := 10 * time.Second
		b := New(Options{
			IsHTTP:                   true,
			Resiliency:               resiliency.New(log),
			ComponentStore:           compstore.New(),
			Meta:                     meta.New(meta.Options{}),
			AppBindingOptionsTimeout: customTimeout,
		})
		assert.Equal(t, customTimeout, b.appBindingOptionsTimeout)
	})

	t.Run("very short timeout causes OPTIONS probe to fail with deadline exceeded", func(t *testing.T) {
		// Set up a mock channel whose InvokeMethod returns a deadline exceeded error,
		// simulating a slow-starting app that exceeds the probe timeout.
		probeTimeout := 500 * time.Millisecond
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:                   true,
			Resiliency:               resiliency.New(log),
			ComponentStore:           compstore.New(),
			Meta:                     meta.New(meta.Options{}),
			AppBindingOptionsTimeout: probeTimeout,
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		mockAppChannel.On(
			"InvokeMethod",
			mock.MatchedBy(func(ctx context.Context) bool {
				d, ok := ctx.Deadline()
				if !ok {
					return false
				}
				remaining := time.Until(d)
				return remaining > 0 && remaining <= probeTimeout
			}),
			mock.Anything,
		).Return(nil, context.DeadlineExceeded)
		m := &rtmock.Binding{}
		b.compStore.AddInputBinding("slow-app", m)

		err := b.StartReadingFromBindings(t.Context())
		require.Error(t, err, "expected OPTIONS probe to fail when app is slow to respond")
		mockAppChannel.AssertExpectations(t)
	})
}

func TestGetSubscribedBindingsGRPC(t *testing.T) {
	secP, err := security.New(t.Context(), security.Options{
		TrustAnchors:            []byte("test"),
		AppID:                   "test",
		ControlPlaneTrustDomain: "test.example.com",
		ControlPlaneNamespace:   "default",
		MTLSEnabled:             false,
		OverrideCertRequestFn: func(context.Context, []byte) (*spiffe.SVIDResponse, error) {
			return nil, nil
		},
		Healthz: healthz.New(),
	})
	require.NoError(t, err)

	go secP.Run(t.Context())

	sec, err := secP.Handler(t.Context())
	require.NoError(t, err)

	testCases := []struct {
		name             string
		expectedResponse []string
		responseError    error
		responseFromApp  []string
	}{
		{
			name:             "get list of subscriber bindings success",
			expectedResponse: []string{"binding1", "binding2"},
			responseFromApp:  []string{"binding1", "binding2"},
		},
		{
			name:             "get list of subscriber bindings error from app",
			expectedResponse: []string{},
			responseError:    assert.AnError,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			grpcServer, port := testinggrpc.StartTestAppCallbackGRPCServer(t, &channelt.MockServer{
				Error:    tc.responseError,
				Bindings: tc.responseFromApp,
			})
			b := New(Options{
				IsHTTP:         false,
				Resiliency:     resiliency.New(log),
				ComponentStore: compstore.New(),
				Meta:           meta.New(meta.Options{}),
				GRPC:           manager.NewManager(sec, modes.StandaloneMode, &manager.AppChannelConfig{Port: port}),
			})
			// create mock application server first
			defer grpcServer.Stop()
			// act
			resp, _ := b.getSubscribedBindingsGRPC(t.Context())

			// assert
			assert.Equal(t, tc.expectedResponse, resp, "expected response to match")
		})
	}
}

func TestReadInputBindings(t *testing.T) {
	const (
		testInputBindingName   = "inputbinding"
		testInputBindingMethod = "inputbinding"
	)

	t.Run("app acknowledge, no retry", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		fakeBindingResp := invokev1.NewInvokeMethodResponse(200, "OK", nil)
		defer fakeBindingResp.Close()

		fakeReq := invokev1.NewInvokeMethodRequest(testInputBindingMethod).
			WithHTTPExtension(http.MethodPost, "").
			WithRawDataBytes(rtmock.TestInputBindingData).
			WithContentType("application/json").
			WithMetadata(map[string][]string{})
		defer fakeReq.Close()

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("OK").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(daprt.MatchContextInterface), matchDaprRequestMethod(testInputBindingMethod)).Return(fakeBindingResp, nil)
		mockAppChannel.On("InvokeMethod", mock.MatchedBy(daprt.MatchContextInterface), fakeReq).Return(fakeResp, nil)

		b.compStore.AddInputBindingRoute(testInputBindingName, testInputBindingName)

		mockBinding := rtmock.Binding{}
		ch := make(chan bool, 1)
		mockBinding.ReadErrorCh = ch
		comp := componentsV1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name: testInputBindingName,
			},
		}
		b.startInputBinding(t.Context(), comp, &mockBinding)

		assert.False(t, <-ch)
	})

	t.Run("app returns error", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		fakeBindingReq := invokev1.NewInvokeMethodRequest(testInputBindingMethod).
			WithHTTPExtension(http.MethodOptions, "").
			WithContentType(invokev1.JSONContentType)
		defer fakeBindingReq.Close()

		fakeBindingResp := invokev1.NewInvokeMethodResponse(200, "OK", nil)
		defer fakeBindingResp.Close()

		fakeReq := invokev1.NewInvokeMethodRequest(testInputBindingMethod).
			WithHTTPExtension(http.MethodPost, "").
			WithRawDataBytes(rtmock.TestInputBindingData).
			WithContentType("application/json").
			WithMetadata(map[string][]string{})
		defer fakeReq.Close()

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(500, "Internal Error", nil).
			WithRawDataString("Internal Error").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(daprt.MatchContextInterface), fakeBindingReq).Return(fakeBindingResp, nil)
		mockAppChannel.On("InvokeMethod", mock.MatchedBy(daprt.MatchContextInterface), fakeReq).Return(fakeResp, nil)

		b.compStore.AddInputBindingRoute(testInputBindingName, testInputBindingName)

		mockBinding := rtmock.Binding{}
		ch := make(chan bool, 1)
		mockBinding.ReadErrorCh = ch
		comp := componentsV1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name: testInputBindingName,
			},
		}
		b.startInputBinding(t.Context(), comp, &mockBinding)

		assert.True(t, <-ch)
	})

	t.Run("binding has data and metadata", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		fakeBindingReq := invokev1.NewInvokeMethodRequest(testInputBindingMethod).
			WithHTTPExtension(http.MethodOptions, "").
			WithContentType(invokev1.JSONContentType)
		defer fakeBindingReq.Close()

		fakeBindingResp := invokev1.NewInvokeMethodResponse(200, "OK", nil)
		defer fakeBindingResp.Close()

		fakeReq := invokev1.NewInvokeMethodRequest(testInputBindingMethod).
			WithHTTPExtension(http.MethodPost, "").
			WithRawDataBytes(rtmock.TestInputBindingData).
			WithContentType("application/json").
			WithMetadata(map[string][]string{"bindings": {"input"}})
		defer fakeReq.Close()

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("OK").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(daprt.MatchContextInterface), matchDaprRequestMethod(testInputBindingMethod)).Return(fakeBindingResp, nil)
		mockAppChannel.On("InvokeMethod", mock.MatchedBy(daprt.MatchContextInterface), fakeReq).Return(fakeResp, nil)

		b.compStore.AddInputBindingRoute(testInputBindingName, testInputBindingName)

		mockBinding := rtmock.Binding{Metadata: map[string]string{"bindings": "input"}}
		ch := make(chan bool, 1)
		mockBinding.ReadErrorCh = ch

		comp := componentsV1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name: testInputBindingName,
			},
		}
		b.startInputBinding(t.Context(), comp, &mockBinding)

		assert.Equal(t, string(rtmock.TestInputBindingData), mockBinding.Data)
	})

	t.Run("start and stop reading", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		fakeReq := invokev1.NewInvokeMethodRequest("").
			WithHTTPExtension(http.MethodOptions, "").
			WithContentType("application/json")
		defer fakeReq.Close()

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(daprt.MatchContextInterface), fakeReq).Return(fakeResp, nil)

		closeCh := make(chan struct{})
		defer close(closeCh)

		mockBinding := &daprt.MockBinding{}
		mockBinding.SetOnReadCloseCh(closeCh)
		mockBinding.On("Read", mock.MatchedBy(daprt.MatchContextInterface), mock.Anything).Return(nil).Once()

		comp := componentsV1alpha1.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name: testInputBindingName,
			},
		}
		b.compStore.AddInputBinding(testInputBindingName, mockBinding)
		b.startInputBinding(t.Context(), comp, mockBinding)

		time.Sleep(80 * time.Millisecond)

		b.Close(comp)

		select {
		case <-closeCh:
			// All good
		case <-time.After(time.Second):
			t.Fatal("timeout while waiting for binding to stop reading")
		}

		mockBinding.AssertNumberOfCalls(t, "Read", 1)
	})
}

func TestInvokeOutputBindings(t *testing.T) {
	t.Run("output binding missing operation", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		_, err := b.SendToOutputBinding(t.Context(), "mockBinding", &bindings.InvokeRequest{
			Data: []byte(""),
		})
		require.Error(t, err)
		assert.Equal(t, "operation field is missing from request", err.Error())
	})

	t.Run("output binding valid operation", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		b.compStore.AddOutputBinding("mockBinding", &rtmock.Binding{})

		_, err := b.SendToOutputBinding(t.Context(), "mockBinding", &bindings.InvokeRequest{
			Data:      []byte(""),
			Operation: bindings.CreateOperation,
		})
		require.NoError(t, err)
	})

	t.Run("output binding invalid operation", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		b := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
		})
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		b.compStore.AddOutputBinding("mockBinding", &rtmock.Binding{})

		_, err := b.SendToOutputBinding(t.Context(), "mockBinding", &bindings.InvokeRequest{
			Data:      []byte(""),
			Operation: bindings.GetOperation,
		})
		require.Error(t, err)
		assert.Equal(t, "binding mockBinding does not support operation get. supported operations:create list", err.Error())
	})
}

func TestBindingTracingHttp(t *testing.T) {
	b := New(Options{
		IsHTTP:         true,
		Resiliency:     resiliency.New(log),
		ComponentStore: compstore.New(),
		Meta:           meta.New(meta.Options{}),
	})

	t.Run("traceparent passed through with response status code 200", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		mockAppChannel.On("InvokeMethod", mock.Anything, mock.Anything).Return(invokev1.NewInvokeMethodResponse(200, "OK", nil), nil)
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		_, err := b.sendBindingEventToApp(t.Context(), "mockBinding", []byte(""), map[string]string{"traceparent": "00-d97eeaf10b4d00dc6ba794f3a41c5268-09462d216dd14deb-01"})
		require.NoError(t, err)
		mockAppChannel.AssertCalled(t, "InvokeMethod", mock.Anything, mock.Anything)
		assert.Len(t, mockAppChannel.Calls, 1)
		req := mockAppChannel.Calls[0].Arguments.Get(1).(*invokev1.InvokeMethodRequest)
		assert.Contains(t, req.Metadata(), "traceparent")
		assert.Contains(t, req.Metadata()["traceparent"].GetValues(), "00-d97eeaf10b4d00dc6ba794f3a41c5268-09462d216dd14deb-01")
	})

	t.Run("traceparent passed through with response status code 204", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		mockAppChannel.On("InvokeMethod", mock.Anything, mock.Anything).Return(invokev1.NewInvokeMethodResponse(204, "OK", nil), nil)
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		_, err := b.sendBindingEventToApp(t.Context(), "mockBinding", []byte(""), map[string]string{"traceparent": "00-d97eeaf10b4d00dc6ba794f3a41c5268-09462d216dd14deb-01"})
		require.NoError(t, err)
		mockAppChannel.AssertCalled(t, "InvokeMethod", mock.Anything, mock.Anything)
		assert.Len(t, mockAppChannel.Calls, 1)
		req := mockAppChannel.Calls[0].Arguments.Get(1).(*invokev1.InvokeMethodRequest)
		assert.Contains(t, req.Metadata(), "traceparent")
		assert.Contains(t, req.Metadata()["traceparent"].GetValues(), "00-d97eeaf10b4d00dc6ba794f3a41c5268-09462d216dd14deb-01")
	})

	t.Run("bad traceparent does not fail request", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		mockAppChannel.On("InvokeMethod", mock.Anything, mock.Anything).Return(invokev1.NewInvokeMethodResponse(200, "OK", nil), nil)
		b.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		_, err := b.sendBindingEventToApp(t.Context(), "mockBinding", []byte(""), map[string]string{"traceparent": "I am not a traceparent"})
		require.NoError(t, err)
		mockAppChannel.AssertCalled(t, "InvokeMethod", mock.Anything, mock.Anything)
		assert.Len(t, mockAppChannel.Calls, 1)
	})

	t.Run("incoming traceparent and tracestate preserved with tracing enabled", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		mockAppChannel.On("InvokeMethod", mock.Anything, mock.Anything).Return(invokev1.NewInvokeMethodResponse(200, "OK", nil), nil)
		bTracing := New(Options{
			IsHTTP:         true,
			Resiliency:     resiliency.New(log),
			ComponentStore: compstore.New(),
			Meta:           meta.New(meta.Options{}),
			TracingSpec:    &config.TracingSpec{SamplingRate: "1"},
		})
		bTracing.channels = new(channels.Channels).WithAppChannel(mockAppChannel)

		traceparent := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		tracestate := "vendor=abc"
		_, err := bTracing.sendBindingEventToApp(t.Context(), "mockBinding", []byte(""), map[string]string{
			"traceparent": traceparent,
			"tracestate":  tracestate,
		})
		require.NoError(t, err)
		require.Len(t, mockAppChannel.Calls, 1)

		req := mockAppChannel.Calls[0].Arguments.Get(1).(*invokev1.InvokeMethodRequest)
		assert.Equal(t, []string{traceparent}, req.Metadata()["traceparent"].GetValues())
		assert.Equal(t, []string{tracestate}, req.Metadata()["tracestate"].GetValues())

		appCtx := mockAppChannel.Calls[0].Arguments.Get(0).(context.Context)
		wantSC, ok := diag.SpanContextFromW3CString(traceparent)
		require.True(t, ok)
		wantSC = wantSC.WithTraceState(*diag.TraceStateFromW3CString(tracestate))
		assert.True(t, trace.SpanContextFromContext(appCtx).Equal(wantSC))
	})
}

type captureBindingTraceServer struct {
	runtimev1pb.UnimplementedAppCallbackServer
	req *runtimev1pb.BindingEventRequest
	md  metadata.MD
}

func (s *captureBindingTraceServer) OnBindingEvent(ctx context.Context, in *runtimev1pb.BindingEventRequest) (*runtimev1pb.BindingEventResponse, error) {
	s.req = in
	s.md, _ = metadata.FromIncomingContext(ctx)
	return &runtimev1pb.BindingEventResponse{}, nil
}

func TestBindingTracingGRPC(t *testing.T) {
	capture := &captureBindingTraceServer{}
	grpcServer, port := testinggrpc.StartTestAppCallbackGRPCServer(t, capture)
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", port), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	mgr := manager.NewManager(nil, modes.StandaloneMode, &manager.AppChannelConfig{Port: port})
	mgr.SetAppClientConn(conn)

	b := New(Options{
		IsHTTP:         false,
		Resiliency:     resiliency.New(log),
		ComponentStore: compstore.New(),
		Meta:           meta.New(meta.Options{}),
		GRPC:           mgr,
		TracingSpec:    &config.TracingSpec{SamplingRate: "1"},
	})

	traceparent := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	tracestate := "vendor=abc"
	_, err = b.sendBindingEventToApp(t.Context(), "mockBinding", []byte(""), map[string]string{
		"traceparent": traceparent,
		"tracestate":  tracestate,
	})
	require.NoError(t, err)
	require.NotNil(t, capture.req)
	assert.Equal(t, traceparent, capture.req.GetMetadata()["traceparent"])
	assert.Equal(t, tracestate, capture.req.GetMetadata()["tracestate"])
	assert.Equal(t, []string{traceparent}, capture.md.Get("traceparent"))
	assert.Equal(t, []string{tracestate}, capture.md.Get("tracestate"))
}

func TestBindingResiliency(t *testing.T) {
	b := New(Options{
		Resiliency:     resiliency.FromConfigurations(logger.NewLogger("test"), daprt.TestResiliency),
		Registry:       registry.New(registry.NewOptions()).Bindings(),
		ComponentStore: compstore.New(),
		Meta:           meta.New(meta.Options{}),
	})

	failingChannel := daprt.FailingAppChannel{
		Failure: daprt.NewFailure(
			map[string]int{
				"inputFailingKey": 1,
			},
			map[string]time.Duration{
				"inputTimeoutKey": time.Second * 10,
			},
			map[string]int{},
		),
		KeyFunc: func(req *invokev1.InvokeMethodRequest) string {
			r, _ := io.ReadAll(req.RawData())
			return string(r)
		},
	}

	b.channels = new(channels.Channels).WithAppChannel(&failingChannel)
	b.isHTTP = true

	failingBinding := daprt.FailingBinding{
		Failure: daprt.NewFailure(
			map[string]int{
				"outputFailingKey": 1,
			},
			map[string]time.Duration{
				"outputTimeoutKey": time.Second * 10,
			},
			map[string]int{},
		),
	}

	b.registry.RegisterOutputBinding(
		func(_ logger.Logger) bindings.OutputBinding {
			return &failingBinding
		},
		"failingoutput",
	)

	output := componentsV1alpha1.Component{}
	output.Name = "failOutput"
	output.Spec.Type = "bindings.failingoutput"
	err := b.Init(t.Context(), output)
	require.NoError(t, err)

	t.Run("output binding retries on failure with resiliency", func(t *testing.T) {
		req := &bindings.InvokeRequest{
			Data:      []byte("outputFailingKey"),
			Operation: "create",
		}
		_, err := b.SendToOutputBinding(t.Context(), "failOutput", req)

		require.NoError(t, err)
		assert.Equal(t, 2, failingBinding.Failure.CallCount("outputFailingKey"))
	})

	t.Run("output binding times out with resiliency", func(t *testing.T) {
		req := &bindings.InvokeRequest{
			Data:      []byte("outputTimeoutKey"),
			Operation: "create",
		}
		start := time.Now()
		_, err := b.SendToOutputBinding(t.Context(), "failOutput", req)
		end := time.Now()

		require.Error(t, err)
		assert.Equal(t, 2, failingBinding.Failure.CallCount("outputTimeoutKey"))
		assert.Less(t, end.Sub(start), time.Second*10)
	})

	t.Run("input binding retries on failure with resiliency", func(t *testing.T) {
		_, err := b.sendBindingEventToApp(t.Context(), "failingInputBinding", []byte("inputFailingKey"), map[string]string{})

		require.NoError(t, err)
		assert.Equal(t, 2, failingChannel.Failure.CallCount("inputFailingKey"))
	})

	t.Run("input binding times out with resiliency", func(t *testing.T) {
		start := time.Now()
		_, err := b.sendBindingEventToApp(t.Context(), "failingInputBinding", []byte("inputTimeoutKey"), map[string]string{})
		end := time.Now()

		require.Error(t, err)
		assert.Equal(t, 2, failingChannel.Failure.CallCount("inputTimeoutKey"))
		assert.Less(t, end.Sub(start), time.Second*10)
	})
}

func TestStopReadingFromBindingsDoesNotHoldLockDuringDrain(t *testing.T) {
	b := &binding{}

	// Simulate an output-binding send still in flight when
	// StopReadingFromBindings is called. Nothing calls Done on this until
	// after the lock-acquisition check below, so if the lock is held across
	// the wait, acquiring it will hang.
	b.wg.Add(1)

	stopDone := make(chan struct{})
	go func() {
		b.StopReadingFromBindings(false)
		close(stopDone)
	}()

	time.Sleep(100 * time.Millisecond)

	lockAcquired := make(chan struct{})
	go func() {
		b.lock.Lock()
		b.lock.Unlock() //nolint:staticcheck // SA2001: intentional lock-acquisition probe
		close(lockAcquired)
	}()

	select {
	case <-lockAcquired:
	case <-time.After(time.Second):
		t.Fatal("lock still held while StopReadingFromBindings waits on an in-flight send")
	}

	b.wg.Done()

	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("StopReadingFromBindings did not return after the in-flight send completed")
	}
}

func matchDaprRequestMethod(method string) any {
	return mock.MatchedBy(func(req *invokev1.InvokeMethodRequest) bool {
		if req == nil || req.Message() == nil || req.Message().GetMethod() != method {
			return false
		}

		return true
	})
}
