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

package crossnamespace

import (
	"context"
	nethttp "net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(crossnamespaceproxy))
}

// crossnamespaceproxy ensures an app in another namespace cannot invoke a
// user actor by sending the internal CallActor method through its own
// sidecar's gRPC proxy, which relays it under the sidecar's identity.
type crossnamespaceproxy struct {
	sentry   *sentry.Sentry
	place    *placement.Placement
	sched    *scheduler.Scheduler
	host     *daprd.Daprd
	attacker *daprd.Daprd
	calls    atomic.Int32
}

func (c *crossnamespaceproxy) Setup(t *testing.T) []framework.Option {
	actorApp := app.New(t,
		app.WithConfig(`{"entities": ["mytype"]}`),
		app.WithHandlerFunc("/actors/mytype/", func(nethttp.ResponseWriter, *nethttp.Request) {
			c.calls.Add(1)
		}),
	)
	c.sentry = sentry.New(t)
	c.place = placement.New(t, placement.WithSentry(t, c.sentry))
	c.sched = scheduler.New(t,
		scheduler.WithSentry(c.sentry),
		scheduler.WithID("dapr-scheduler-server-0"),
	)
	c.host = daprd.New(t,
		daprd.WithSentry(t, c.sentry),
		daprd.WithInMemoryActorStateStore("mystore"),
		daprd.WithAppPort(actorApp.Port()),
		daprd.WithPlacement(c.place),
		daprd.WithScheduler(c.sched),
	)
	c.attacker = daprd.New(t,
		daprd.WithSentry(t, c.sentry),
		daprd.WithNamespace("other-ns"),
	)

	return []framework.Option{
		framework.WithProcesses(actorApp, c.sentry, c.place, c.sched, c.host, c.attacker),
	}
}

func (c *crossnamespaceproxy) Run(t *testing.T, ctx context.Context) {
	c.sentry.WaitUntilRunning(t, ctx)
	c.place.WaitUntilRunning(t, ctx)
	c.sched.WaitUntilRunning(t, ctx)
	c.host.WaitUntilRunning(t, ctx)
	c.attacker.WaitUntilRunning(t, ctx)

	pctx := metadata.AppendToOutgoingContext(ctx, "dapr-app-id", c.host.AppID()+"."+c.host.Namespace())
	_, err := internalv1pb.NewServiceInvocationClient(c.attacker.GRPCConn(t, ctx)).CallActor(pctx,
		internalv1pb.NewInternalInvokeRequest("foo").WithActor("mytype", "1"),
	)
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	assert.Zero(t, c.calls.Load())
}
