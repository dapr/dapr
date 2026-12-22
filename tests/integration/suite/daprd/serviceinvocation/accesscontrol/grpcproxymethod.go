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

package accesscontrol

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	procgrpc "github.com/dapr/dapr/tests/integration/framework/process/grpc"
	"github.com/dapr/dapr/tests/integration/framework/process/grpc/app"
	testpb "github.com/dapr/dapr/tests/integration/framework/process/grpc/app/proto"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(grpcproxymethod))
}

// grpcproxymethod verifies that a proxied gRPC call whose method name is not
// in canonical form is refused before the access control policy is evaluated,
// so that the app never routes a name other than the one the policy checked.
type grpcproxymethod struct {
	sentry *sentry.Sentry
	caller *daprd.Daprd
	callee *daprd.Daprd

	// methods holds the full method name of every call the app received.
	methods chan string
}

func (g *grpcproxymethod) Setup(t *testing.T) []framework.Option {
	g.methods = make(chan string, 10)

	// The app answers every method, registered or not, like a server which
	// normalizes or decodes the path before routing would.
	srv := app.New(t,
		app.WithPingFn(func(context.Context, *testpb.PingRequest) (*testpb.PingResponse, error) {
			g.methods <- "/dapr.io.testproto.TestService/Ping"
			return new(testpb.PingResponse), nil
		}),
		app.WithGRPCOptions(procgrpc.WithServerOption(func(*testing.T, context.Context) grpc.ServerOption {
			return grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
				method, _ := grpc.MethodFromServerStream(stream)
				g.methods <- method
				if err := stream.RecvMsg(new(testpb.PingRequest)); err != nil {
					return err
				}
				return stream.SendMsg(new(testpb.PingResponse))
			})
		})),
	)

	g.sentry = sentry.New(t)
	g.caller = daprd.New(t,
		daprd.WithSentry(t, g.sentry),
		daprd.WithAppProtocol("grpc"),
	)
	g.callee = daprd.New(t,
		daprd.WithSentry(t, g.sentry),
		daprd.WithAppProtocol("grpc"),
		daprd.WithAppPort(srv.Port(t)),
		daprd.WithConfigManifests(t, fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: acl
spec:
  accessControl:
    defaultAction: allow
    trustDomain: public
    policies:
    - appId: %s
      defaultAction: allow
      trustDomain: public
      namespace: %s
      operations:
      - name: /dapr.io.testproto.TestService/Ping
        action: deny
`, g.caller.AppID(), g.caller.Namespace())),
	)

	return []framework.Option{
		framework.WithProcesses(srv, g.sentry, g.caller, g.callee),
	}
}

func (g *grpcproxymethod) Run(t *testing.T, ctx context.Context) {
	g.sentry.WaitUntilRunning(t, ctx)
	g.caller.WaitUntilRunning(t, ctx)
	g.callee.WaitUntilRunning(t, ctx)

	conn := g.caller.GRPCConn(t, ctx)
	ctx = metadata.AppendToOutgoingContext(ctx, "dapr-app-id", g.callee.AppID())
	invoke := func(method string) error {
		return conn.Invoke(ctx, method, new(testpb.PingRequest), new(testpb.PingResponse))
	}

	// A call returns after the app handled it, so an empty channel after a
	// refused call shows it never reached the app.
	require.NoError(t, invoke("/dapr.io.testproto.TestService/Pong"))
	require.Len(t, g.methods, 1)
	assert.Equal(t, "/dapr.io.testproto.TestService/Pong", <-g.methods)

	err := invoke("/dapr.io.testproto.TestService/Ping")
	assert.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
	assert.Empty(t, g.methods)

	for _, method := range []string{
		"/dapr.io.testproto.TestService//../Ping",
		"/dapr.io.testproto.TestService/../Ping",
		"/dapr.io.testproto.TestService/./Ping",
		"/dapr.io.testproto.TestService//Ping",
		"/dapr.io.testproto.TestService/Ping/",
		"/dapr.io.testproto.TestService/%50ing",
	} {
		err := invoke(method)
		assert.Equal(t, codes.InvalidArgument, status.Code(err), "%s: %v", method, err)
		select {
		case got := <-g.methods:
			assert.Fail(t, "call reached the app", "sent %s, app received %s", method, got)
		default:
		}
	}

	// The sidecars still proxy canonical names afterwards.
	require.NoError(t, invoke("/dapr.io.testproto.TestService/Pong"))
	assert.Equal(t, "/dapr.io.testproto.TestService/Pong", <-g.methods)
}
