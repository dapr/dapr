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
	"strings"
	"sync"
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
	suite.Register(new(idtraversalencoded))
}

// idtraversalencoded ensures actor IDs with percent-encoded separators,
// backslashes, control characters or dot segments received on the internal
// CallActor method never reach the hosting app.
type idtraversalencoded struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	host   *daprd.Daprd

	lock        sync.Mutex
	paths       []string
	secretCalls atomic.Int32
}

func (i *idtraversalencoded) Setup(t *testing.T) []framework.Option {
	actorApp := app.New(t,
		app.WithConfig(`{"entities": ["mytype"]}`),
		app.WithHandlerFunc("/actors/mytype/", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
			i.lock.Lock()
			defer i.lock.Unlock()
			i.paths = append(i.paths, r.URL.Path)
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

func (i *idtraversalencoded) Run(t *testing.T, ctx context.Context) {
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

	for _, id := range []string{
		"%2e%2e%2f%2e%2e%2f%2e%2e%2fadmin%2fsecret",
		"x%2F..%2F..%2F..%2Fadmin%2Fsecret",
		"%2E%2E",
		`x\..\..\..\admin\secret`,
		"x%5C..%5Cadmin",
		"x\r\nX-Injected: 1",
		"x\x00",
		"..",
		".",
		"../../admin/secret",
		"/admin/secret",
	} {
		_, err := client.CallActor(ctx,
			internalv1pb.NewInternalInvokeRequest("foo").WithActor("mytype", id),
		)
		require.Equal(t, codes.InvalidArgument, status.Code(err), "id: %q, err: %v", id, err)
	}

	assert.Zero(t, i.secretCalls.Load())

	i.lock.Lock()
	defer i.lock.Unlock()
	require.NotEmpty(t, i.paths)
	for _, p := range i.paths {
		assert.True(t, strings.HasPrefix(p, "/actors/mytype/plain"), "unexpected app call: %q", p)
	}
}
