/*
Copyright 2021 The Dapr Authors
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

package messaging

import (
	"context"
	"net"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/pkg/config"
	diagConsts "github.com/dapr/dapr/pkg/diagnostics/consts"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	securityConsts "github.com/dapr/dapr/pkg/security/consts"
)

func connectionFn(ctx context.Context, address, id string, namespace string, customOpts ...grpc.DialOption) (*grpc.ClientConn, func(bool), error) {
	conn, err := grpc.Dial(id, //nolint:staticcheck
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, s string) (net.Conn, error) {
			// Don't actually connect to anything
			return &net.TCPConn{}, nil
		}),
	)
	if err != nil {
		return nil, func(bool) {}, err
	}
	teardown := func(bool) { conn.Close() }
	return conn, teardown, err
}

func appClientFn() (grpc.ClientConnInterface, func(bool), error) {
	appClient, teardown, err := connectionFn(context.Background(), "a:123", "a", "")
	return appClient, teardown, err
}

func TestNewProxy(t *testing.T) {
	p := NewProxy(ProxyOpts{
		ConnectionFactory: connectionFn,
		AppClientFn:       appClientFn,
		AppID:             "a",
		ACL:               nil,
		Resiliency:        resiliency.New(nil),
	})
	proxy := p.(*proxy)

	assert.Equal(t, "a", proxy.appID)
	assert.NotNil(t, proxy.connectionFactory)
	assert.Equal(t, reflect.ValueOf(connectionFn).Pointer(), reflect.ValueOf(proxy.connectionFactory).Pointer())
}

func TestSetRemoteAppFn(t *testing.T) {
	p := NewProxy(ProxyOpts{
		ConnectionFactory: connectionFn,
		AppClientFn:       appClientFn,
		AppID:             "a",
		ACL:               nil,
		Resiliency:        resiliency.New(nil),
	})
	p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
		return remoteApp{
			id: "a",
		}, nil
	})

	proxy := p.(*proxy)
	app, err := proxy.remoteAppFn(t.Context(), "a")

	require.NoError(t, err)
	assert.Equal(t, "a", app.id)
}

func TestSetTelemetryFn(t *testing.T) {
	p := NewProxy(ProxyOpts{
		ConnectionFactory: connectionFn,
		AppClientFn:       appClientFn,
		AppID:             "a",
		ACL:               nil,
		Resiliency:        resiliency.New(nil),
	})
	p.SetTelemetryFn(func(ctx context.Context) context.Context {
		return ctx
	})

	proxy := p.(*proxy)
	ctx := metadata.NewOutgoingContext(t.Context(), metadata.MD{"a": []string{"b"}})
	ctx = proxy.telemetryFn(ctx)

	md, _ := metadata.FromOutgoingContext(ctx)
	assert.Equal(t, "b", md["a"][0])
}

func TestHandler(t *testing.T) {
	p := NewProxy(ProxyOpts{
		ConnectionFactory: connectionFn,
		AppClientFn:       appClientFn,
		AppID:             "a",
		Resiliency:        resiliency.New(nil),
	})
	h := p.Handler()

	assert.NotNil(t, h)
}

func TestIntercept(t *testing.T) {
	t.Run("no app-id in metadata", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})

		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{
				id: "a",
			}, nil
		})

		ctx := metadata.NewOutgoingContext(t.Context(), metadata.MD{"a": []string{"b"}})
		proxy := p.(*proxy)
		_, conn, _, teardown, err := proxy.intercept(ctx, "/test", false)
		defer teardown(true)

		require.Error(t, err)
		assert.Nil(t, conn)
	})

	t.Run("app-id exists in metadata", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})

		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{
				id: "a",
			}, nil
		})

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyAppIDKey: []string{"b"}})
		proxy := p.(*proxy)
		_, _, _, _, err := proxy.intercept(ctx, "/test", false)

		require.NoError(t, err)
	})

	t.Run("proxy to the app", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
			AppendAppTokenFn: func(ctx context.Context) context.Context {
				return metadata.AppendToOutgoingContext(ctx, securityConsts.APITokenHeader, "token1")
			},
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})

		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{
				id: "a",
			}, nil
		})

		t.Setenv(securityConsts.AppAPITokenEnvVar, "token1")

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyAppIDKey: []string{"a"}, securityConsts.APITokenHeader: []string{"oldtoken"}})
		proxy := p.(*proxy)
		ctx, conn, _, teardown, err := proxy.intercept(ctx, "/test", false)
		defer teardown(true)

		require.NoError(t, err)
		assert.NotNil(t, conn)
		assert.Equal(t, "a", conn.Target())

		md, _ := metadata.FromOutgoingContext(ctx)
		assert.Equal(t, "token1", md[securityConsts.APITokenHeader][0])
	})

	t.Run("proxy to a remote app", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			ctx = metadata.AppendToOutgoingContext(ctx, "a", "b")
			return ctx
		})

		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{
				id: "b",
			}, nil
		})

		t.Setenv(securityConsts.AppAPITokenEnvVar, "token1")

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyAppIDKey: []string{"b"}})
		proxy := p.(*proxy)
		ctx, conn, _, teardown, err := proxy.intercept(ctx, "/test", true)
		defer teardown(true)

		require.NoError(t, err)
		assert.NotNil(t, conn)
		assert.Equal(t, "b", conn.Target())

		md, _ := metadata.FromOutgoingContext(ctx)
		assert.Equal(t, "b", md["a"][0])
		assert.Equal(t, "a", md[invokev1.CallerIDHeader][0])
		assert.Equal(t, "b", md[invokev1.CalleeIDHeader][0])
		assert.NotContains(t, md, securityConsts.APITokenHeader)
	})

	t.Run("proxy to a remote app replaces identity metadata", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Namespace:         "ns-a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})
		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{id: s}, nil
		})

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{
			invokev1.CalleeIDHeader:        []string{"b", "other"},
			invokev1.CallerIDHeader:        []string{"admin"},
			invokev1.CallerNamespaceHeader: []string{"kube-system"},
		})
		ctx, _, _, teardown, err := p.(*proxy).intercept(ctx, "/test", true)
		defer teardown(true)
		require.NoError(t, err)

		md, _ := metadata.FromOutgoingContext(ctx)
		assert.Equal(t, []string{"a"}, md.Get(invokev1.CallerIDHeader))
		assert.Equal(t, []string{"ns-a"}, md.Get(invokev1.CallerNamespaceHeader))
		assert.Equal(t, []string{"b"}, md.Get(invokev1.CalleeIDHeader))
	})

	t.Run("refuses to relay the internal API to a remote app", func(t *testing.T) {
		newProxy := func() *proxy {
			p := NewProxy(ProxyOpts{
				ConnectionFactory: connectionFn,
				AppClientFn:       appClientFn,
				AppID:             "a",
				Resiliency:        resiliency.New(nil),
			})
			p.SetTelemetryFn(func(ctx context.Context) context.Context {
				return ctx
			})
			p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
				return remoteApp{id: s, address: s + ":123"}, nil
			})
			return p.(*proxy)
		}

		for _, name := range []string{
			"/dapr.proto.internals.v1.ServiceInvocation/CallLocal",
			"/dapr.proto.internals.v1.ServiceInvocation/CallLocalStream",
			"/dapr.proto.internals.v1.ServiceInvocation/CallActor",
			"/dapr.proto.internals.v1.ServiceInvocation/CallActorReminder",
			"/dapr.proto.internals.v1.ServiceInvocation/CallActorStream",
			"/dapr.proto.internals.v2.Anything/Method",
		} {
			ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyAppIDKey: []string{"b"}})
			_, conn, pt, teardown, err := newProxy().intercept(ctx, name, true)
			teardown(true)
			require.Equal(t, codes.PermissionDenied, status.Code(err), "method %s", name)
			assert.Nil(t, conn, "method %s", name)
			assert.Nil(t, pt, "method %s", name)
		}

		// Services of the app itself are still relayed, whatever their name.
		for _, name := range []string{
			"/dapr.proto.internalsx.v1.ServiceInvocation/CallActor",
			"/myapp.dapr.proto.internals.v1.ServiceInvocation/CallActor",
			"/dapr.proto.runtime.v1.Dapr/InvokeService",
		} {
			ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyAppIDKey: []string{"b"}})
			_, conn, _, teardown, err := newProxy().intercept(ctx, name, true)
			teardown(true)
			require.NoError(t, err, "method %s", name)
			assert.NotNil(t, conn, "method %s", name)
		}
	})

	t.Run("app callback services are not proxied", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{id: s, address: s + ":123"}, nil
		})

		for _, name := range []string{
			"/dapr.proto.runtime.v1.AppCallback/OnInvoke",
			"/dapr.proto.runtime.v1.AppCallback/OnTopicEvent",
			"/dapr.proto.runtime.v1.AppCallback/OnBindingEvent",
			"/dapr.proto.runtime.v1.AppCallbackAlpha/OnBulkTopicEventAlpha1",
			"/dapr.proto.runtime.v1.AppCallbackAlpha/OnJobEventAlpha1",
			"/dapr.proto.runtime.v1.AppCallbackHealthCheck/HealthCheck",
		} {
			// "a" is the local app, "b" a remote one.
			for _, appID := range []string{"a", "b"} {
				for _, fromApp := range []bool{true, false} {
					ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyAppIDKey: []string{appID}})
					_, conn, pt, teardown, err := p.(*proxy).intercept(ctx, name, fromApp)
					teardown(true)
					require.Equal(t, codes.PermissionDenied, status.Code(err), "method %s app %s fromApp %t", name, appID, fromApp)
					assert.Nil(t, conn)
					assert.Nil(t, pt)
				}
			}
		}
	})

	t.Run("internal server refuses to relay to a remote app", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})
		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{id: s, address: s + ":123"}, nil
		})

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyCalleeIDKey: []string{"b"}})
		_, conn, pt, teardown, err := p.(*proxy).intercept(ctx, "/test", false)
		defer teardown(true)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Nil(t, conn)
		assert.Nil(t, pt)
	})

	t.Run("same app id in another namespace is not local", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Namespace:         "ns1",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})
		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{id: "a", namespace: "ns2", address: "a:123"}, nil
		})

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyCalleeIDKey: []string{"a.ns2"}})

		_, conn, _, teardown, err := p.(*proxy).intercept(ctx, "/test", false)
		defer teardown(true)
		require.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Nil(t, conn)

		_, conn, pt, teardown, err := p.(*proxy).intercept(ctx, "/test", true)
		defer teardown(true)
		require.NoError(t, err)
		assert.NotNil(t, conn)
		require.NotNil(t, pt)
		assert.Equal(t, "ns2", pt.Namespace)
	})

	t.Run("proxy to the app without mTLS keeps the last identity value", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})
		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{id: "a"}, nil
		})

		// An older caller daprd forwards its app's values, then appends its own.
		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{
			invokev1.CalleeIDHeader:        []string{"a", "other", "a"},
			invokev1.CallerIDHeader:        []string{"admin", "c"},
			invokev1.CallerNamespaceHeader: []string{"ns-c"},
		})
		ctx, _, _, teardown, err := p.(*proxy).intercept(ctx, "/test", false)
		defer teardown(true)
		require.NoError(t, err)

		md, _ := metadata.FromOutgoingContext(ctx)
		assert.Equal(t, []string{"c"}, md.Get(invokev1.CallerIDHeader))
		assert.Equal(t, []string{"ns-c"}, md.Get(invokev1.CallerNamespaceHeader))
		assert.Equal(t, []string{"a"}, md.Get(invokev1.CalleeIDHeader))
	})

	t.Run("self-invocation from the app stamps this app as caller and callee", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Namespace:         "ns-a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})
		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{id: "a", namespace: p.(*proxy).namespace}, nil
		})

		for name, md := range map[string]metadata.MD{
			"no identity metadata": {},
			"spoofed identity metadata": {
				invokev1.CalleeIDHeader:        []string{"a", "other"},
				invokev1.CallerIDHeader:        []string{"admin"},
				invokev1.CallerNamespaceHeader: []string{"kube-system"},
			},
		} {
			t.Run(name, func(t *testing.T) {
				md.Set("dapr-app-id", "a")
				ctx, _, _, teardown, err := p.(*proxy).intercept(metadata.NewIncomingContext(t.Context(), md), "/test", true)
				defer teardown(true)
				require.NoError(t, err)

				out, _ := metadata.FromOutgoingContext(ctx)
				assert.Equal(t, []string{"a"}, out.Get(invokev1.CallerIDHeader))
				assert.Equal(t, []string{"ns-a"}, out.Get(invokev1.CallerNamespaceHeader))
				assert.Equal(t, []string{"a"}, out.Get(invokev1.CalleeIDHeader))
			})
		}
	})

	t.Run("access policies applied", func(t *testing.T) {
		acl := &config.AccessControlList{
			DefaultAction: "deny",
			TrustDomain:   "public",
		}

		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			ACL:               acl,
			Resiliency:        resiliency.New(nil),
		})
		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{
				id:      "a",
				address: "a:123",
			}, nil
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			ctx = metadata.AppendToOutgoingContext(ctx, "a", "b")
			return ctx
		})

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyAppIDKey: []string{"a"}})
		proxy := p.(*proxy)

		_, conn, _, teardown, err := proxy.intercept(ctx, "/test", false)
		defer teardown(true)

		require.Error(t, err)
		assert.Nil(t, conn)
	})

	t.Run("method to the app not in normalized form is rejected", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})
		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{id: "a"}, nil
		})

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyAppIDKey: []string{"a"}})
		for _, name := range []string{
			"/pkg.Service//../Ping",
			"/pkg.Service/../Ping",
			"/pkg.Service/./Ping",
			"/pkg.Service//Ping",
			"/pkg.Service/Ping/",
			"/pkg.Service/%50ing",
			"/pkg.Service%2FPing",
		} {
			t.Run(name, func(t *testing.T) {
				_, conn, _, teardown, err := p.(*proxy).intercept(ctx, name, true)
				defer teardown(true)

				require.Error(t, err)
				assert.Equal(t, codes.InvalidArgument, status.Code(err))
				assert.Nil(t, conn)
			})
		}

		_, conn, _, teardown, err := p.(*proxy).intercept(ctx, "/pkg.Service/Ping", true)
		defer teardown(true)
		require.NoError(t, err)
		assert.NotNil(t, conn)
	})

	t.Run("local app call invokes telemetryFn", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
		})
		called := false
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			called = true
			md, _ := metadata.FromOutgoingContext(ctx)
			md = md.Copy()
			md.Set("traceparent", "00-callee-span-01")
			return metadata.NewOutgoingContext(ctx, md)
		})
		p.SetRemoteAppFn(func(_ context.Context, s string) (remoteApp, error) {
			return remoteApp{id: "a"}, nil
		})

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{
			diagConsts.GRPCProxyAppIDKey: []string{"a"},
			"traceparent":                []string{"00-caller-span-01"},
		})
		outCtx, conn, pt, teardown, err := p.(*proxy).intercept(ctx, "/pkg.Service/Ping", true)
		defer teardown(true)

		require.NoError(t, err)
		assert.NotNil(t, conn)
		assert.Nil(t, pt)
		assert.True(t, called)
		outMD, ok := metadata.FromOutgoingContext(outCtx)
		require.True(t, ok)
		assert.Equal(t, []string{"00-callee-span-01"}, outMD.Get("traceparent"))
	})

	t.Run("SetRemoteAppFn never called", func(t *testing.T) {
		p := NewProxy(ProxyOpts{
			ConnectionFactory: connectionFn,
			AppClientFn:       appClientFn,
			AppID:             "a",
			Resiliency:        resiliency.New(nil),
		})
		p.SetTelemetryFn(func(ctx context.Context) context.Context {
			return ctx
		})

		ctx := metadata.NewIncomingContext(t.Context(), metadata.MD{diagConsts.GRPCProxyAppIDKey: []string{"a"}})
		proxy := p.(*proxy)
		_, conn, _, teardown, err := proxy.intercept(ctx, "/test", false)
		defer teardown(true)

		require.Error(t, err)
		assert.Nil(t, conn)
	})
}

func TestSetLocalIdentityMetadata(t *testing.T) {
	md := metadata.MD{
		invokev1.CalleeIDHeader:        []string{"a", "other"},
		invokev1.CallerIDHeader:        []string{"admin", "not-c"},
		invokev1.CallerNamespaceHeader: []string{"kube-system"},
		"other":                        []string{"kept"},
	}
	setLocalIdentityMetadata(md, "c", "ns-c", "a")
	assert.Equal(t, metadata.MD{
		invokev1.CalleeIDHeader:        []string{"a"},
		invokev1.CallerIDHeader:        []string{"c"},
		invokev1.CallerNamespaceHeader: []string{"ns-c"},
		"other":                        []string{"kept"},
	}, md)
}
