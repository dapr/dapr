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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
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
	suite.Register(new(basic))
}

// basic ensures a peer with an identity in another namespace cannot
// invoke a user actor over the internal CallActor API, while a peer in the
// same namespace can.
type basic struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	host   *daprd.Daprd
	calls  atomic.Int32
}

func (c *basic) Setup(t *testing.T) []framework.Option {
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

	return []framework.Option{
		framework.WithProcesses(actorApp, c.sentry, c.place, c.sched, c.host),
	}
}

func (c *basic) Run(t *testing.T, ctx context.Context) {
	c.sentry.WaitUntilRunning(t, ctx)
	c.place.WaitUntilRunning(t, ctx)
	c.sched.WaitUntilRunning(t, ctx)
	c.host.WaitUntilRunning(t, ctx)

	req := internalv1pb.NewInternalInvokeRequest("foo").WithActor("mytype", "1")

	// The same-namespace call goes first and is retried until the actor type
	// is placed, so the refusal below is not a placement error.
	sameNS := c.host.InternalGRPCClient(t, ctx, c.sentry, "other-app", c.host.Namespace())
	require.EventuallyWithT(t, func(col *assert.CollectT) {
		_, err := sameNS.CallActor(ctx, req)
		assert.NoError(col, err)
	}, time.Second*10, time.Millisecond*10)
	assert.Equal(t, int32(1), c.calls.Load())

	otherNS := c.host.InternalGRPCClient(t, ctx, c.sentry, "attacker", "other-ns")
	_, err := otherNS.CallActor(ctx, req)
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	require.ErrorContains(t, err, "actors cannot be called across namespaces")
	assert.Equal(t, int32(1), c.calls.Load())
}
