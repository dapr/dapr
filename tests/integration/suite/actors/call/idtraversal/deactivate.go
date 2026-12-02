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

package idtraversal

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
	suite.Register(new(deactivate))
}

// deactivate ensures the idle deactivation of an actor whose ID
// was refused does not send a DELETE outside the /actors/ callback path of
// the hosting app.
type deactivate struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	host   *daprd.Daprd

	afterDeactivated atomic.Int32
	secretCalls      atomic.Int32
}

func (i *deactivate) Setup(t *testing.T) []framework.Option {
	actorApp := app.New(t,
		app.WithConfig(`{"entities": ["mytype"], "actorIdleTimeout": "1s"}`),
		app.WithHandlerFunc("/actors/mytype/", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
			if r.Method == nethttp.MethodDelete && r.URL.Path == "/actors/mytype/after" {
				i.afterDeactivated.Add(1)
			}
		}),
		app.WithHandlerFunc("/admin/secret", func(nethttp.ResponseWriter, *nethttp.Request) {
			i.secretCalls.Add(1)
		}),
	)
	i.sentry = sentry.New(t)
	i.place = placement.New(t, placement.WithSentry(t, i.sentry))
	i.sched = scheduler.New(t,
		scheduler.WithSentry(i.sentry),
		scheduler.WithID("dapr-scheduler-server-0"),
	)
	i.host = daprd.New(t,
		daprd.WithSentry(t, i.sentry),
		daprd.WithInMemoryActorStateStore("mystore"),
		daprd.WithAppPort(actorApp.Port()),
		daprd.WithPlacement(i.place),
		daprd.WithScheduler(i.sched),
		daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: acl
spec:
  accessControl:
    defaultAction: deny
    trustDomain: public
`),
	)

	return []framework.Option{
		framework.WithProcesses(actorApp, i.sentry, i.place, i.sched, i.host),
	}
}

func (i *deactivate) Run(t *testing.T, ctx context.Context) {
	i.sentry.WaitUntilRunning(t, ctx)
	i.place.WaitUntilRunning(t, ctx)
	i.sched.WaitUntilRunning(t, ctx)
	i.host.WaitUntilRunning(t, ctx)

	client := i.host.InternalGRPCClient(t, ctx, i.sentry, "attacker", i.host.Namespace())

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := client.CallActor(ctx,
			internalv1pb.NewInternalInvokeRequest("foo").WithActor("mytype", "plain"),
		)
		assert.NoError(c, err)
	}, time.Second*20, time.Millisecond*10)

	_, err := client.CallActor(ctx,
		internalv1pb.NewInternalInvokeRequest("foo").WithActor("mytype", "x/../../../admin/secret#"),
	)
	require.Equal(t, codes.InvalidArgument, status.Code(err), "err: %v", err)

	// An actor activated after the refused one goes idle after it, so its
	// deactivation shows the refused actor's idle time has passed too.
	_, err = client.CallActor(ctx,
		internalv1pb.NewInternalInvokeRequest("foo").WithActor("mytype", "after"),
	)
	require.NoError(t, err)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Positive(c, i.afterDeactivated.Load())
	}, time.Second*15, time.Millisecond*10)

	assert.Zero(t, i.secretCalls.Load())
}
