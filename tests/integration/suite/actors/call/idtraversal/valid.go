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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	suite.Register(new(valid))
}

// valid ensures actor IDs with dots, punctuation and non-ASCII characters
// received on the internal CallActor method are still delivered to the
// hosting app unchanged.
type valid struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	host   *daprd.Daprd

	lock  sync.Mutex
	paths map[string]bool
}

func (i *valid) Setup(t *testing.T) []framework.Option {
	i.paths = make(map[string]bool)
	actorApp := app.New(t,
		app.WithConfig(`{"entities": ["mytype"]}`),
		app.WithHandlerFunc("/actors/mytype/", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
			i.lock.Lock()
			defer i.lock.Unlock()
			i.paths[r.URL.Path] = true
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

func (i *valid) Run(t *testing.T, ctx context.Context) {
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

	ids := []string{
		"a.b-c_d:e",
		"my..actor",
		"...",
		"user@example.com",
		"ünï-çødé",
	}
	for _, id := range ids {
		_, err := client.CallActor(ctx,
			internalv1pb.NewInternalInvokeRequest("foo").WithActor("mytype", id),
		)
		require.NoError(t, err, "id: %q", id)
	}

	i.lock.Lock()
	defer i.lock.Unlock()
	for _, id := range ids {
		assert.True(t, i.paths["/actors/mytype/"+id+"/method/foo"], "id %q not delivered, got: %v", id, i.paths)
	}
}
