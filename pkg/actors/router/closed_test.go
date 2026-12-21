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

package router_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/api"
	placementfake "github.com/dapr/dapr/pkg/actors/internal/placement/fake"
	"github.com/dapr/dapr/pkg/actors/internal/reentrancystore"
	"github.com/dapr/dapr/pkg/actors/router"
	"github.com/dapr/dapr/pkg/actors/table"
	"github.com/dapr/dapr/pkg/actors/targets"
	targetserrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	targetsfake "github.com/dapr/dapr/pkg/actors/targets/fake"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/kit/logger"
)

const (
	closedActorType = "abc"
	closedActorID   = "foo"
)

// closedRouter is a router over one local actor whose first calls fail as
// closed.
type closedRouter struct {
	router  router.Interface
	table   table.Interface
	factory targets.Factory
	calls   atomic.Int32
}

// newClosedRouter returns a router whose actor refuses the first closed calls
// as closed. onClosed runs before each refusal.
func newClosedRouter(t *testing.T, closed int32, onClosed func(*closedRouter)) *closedRouter {
	t.Helper()

	c := new(closedRouter)
	call := func() error {
		if c.calls.Add(1) <= closed {
			if onClosed != nil {
				onClosed(c)
			}
			return targetserrors.NewClosed("lock")
		}
		return nil
	}
	target := targetsfake.New(closedActorType).(*targetsfake.Fake).
		WithInvokeReminder(func(context.Context, *api.Reminder) error { return call() }).
		WithInvokeMethod(func(context.Context, *internalv1pb.InternalInvokeRequest) (*internalv1pb.InternalInvokeResponse, error) {
			return new(internalv1pb.InternalInvokeResponse), call()
		}).
		WithInvokeStream(func(context.Context, *internalv1pb.InternalInvokeRequest, func(*internalv1pb.InternalInvokeResponse) (bool, error)) error {
			return call()
		})
	c.factory = targetsfake.NewFactory().WithGetOrCreate(func(string) targets.Interface { return target })
	c.table = table.New(table.Options{ReentrancyStore: reentrancystore.New()})
	t.Cleanup(func() { require.NoError(t, c.table.Close()) })
	c.register()

	plc := placementfake.New().WithLookupActor(func(ctx context.Context, _ *api.LookupActorRequest) (*api.LookupActorResponse, context.Context, context.CancelCauseFunc, error) {
		return &api.LookupActorResponse{Local: true}, ctx, func(error) {}, nil
	})
	c.router = router.New(router.Options{
		Placement:  plc,
		Table:      c.table,
		Resiliency: resiliency.FromConfigurations(logger.NewLogger("test")),
	})
	return c
}

func (c *closedRouter) register() {
	c.table.RegisterActorTypes(table.RegisterActorTypeOptions{
		Factories: []table.ActorTypeFactory{{Type: closedActorType, Factory: c.factory}},
	})
}

var closedRouterCalls = map[string]func(context.Context, router.Interface) error{
	"Call": func(ctx context.Context, r router.Interface) error {
		_, err := r.Call(ctx, internalv1pb.NewInternalInvokeRequest("method").WithActor(closedActorType, closedActorID))
		return err
	},
	"CallReminder": func(ctx context.Context, r router.Interface) error {
		return r.CallReminder(ctx, &api.Reminder{ActorType: closedActorType, ActorID: closedActorID, Name: "reminder"})
	},
	"CallStream": func(ctx context.Context, r router.Interface) error {
		return r.CallStream(ctx, internalv1pb.NewInternalInvokeRequest("method").WithActor(closedActorType, closedActorID),
			func(*internalv1pb.InternalInvokeResponse) (bool, error) { return true, nil })
	},
}

// The built-in policy waits 1s between attempts. A call that is faster than
// this did not wait for the policy.
const policyInterval = time.Second

func TestClosedLocalActorIsCalledAgainAtOnce(t *testing.T) {
	for name, call := range closedRouterCalls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newClosedRouter(t, 1, nil)

			start := time.Now()
			require.NoError(t, call(t.Context(), c.router))
			assert.Less(t, time.Since(start), policyInterval/2)
			assert.Equal(t, int32(2), c.calls.Load())
		})
	}
}

func TestClosedLocalActorIsCalledAgainAtOnceOnlyOnce(t *testing.T) {
	for name, call := range closedRouterCalls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newClosedRouter(t, 2, nil)

			start := time.Now()
			require.NoError(t, call(t.Context(), c.router))
			assert.GreaterOrEqual(t, time.Since(start), policyInterval)
			assert.Equal(t, int32(3), c.calls.Load())
		})
	}
}

// When the type leaves the table as the actor closes (a worker disconnects
// and comes back), the router must still wait for the policy interval, not
// fail on the missing type.
func TestClosedLocalActorWhoseTypeLeftWaitsForThePolicy(t *testing.T) {
	for name, call := range closedRouterCalls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newClosedRouter(t, 1, func(c *closedRouter) {
				require.NoError(t, c.table.UnRegisterActorTypes(closedActorType))
				time.AfterFunc(policyInterval/4, c.register)
			})

			start := time.Now()
			require.NoError(t, call(t.Context(), c.router))
			assert.GreaterOrEqual(t, time.Since(start), policyInterval)
			assert.Equal(t, int32(2), c.calls.Load())
		})
	}
}

func TestClosedLocalActorWithoutBuiltInRetries(t *testing.T) {
	calls := map[string]func(context.Context, router.Interface) error{
		"CallWithoutRetries": func(ctx context.Context, r router.Interface) error {
			_, err := r.CallWithoutRetries(ctx, internalv1pb.NewInternalInvokeRequest("method").WithActor(closedActorType, closedActorID))
			return err
		},
		"CallReminder with SkipRetries": func(ctx context.Context, r router.Interface) error {
			return r.CallReminder(ctx, &api.Reminder{ActorType: closedActorType, ActorID: closedActorID, Name: "reminder", SkipRetries: true})
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			c := newClosedRouter(t, 1, nil)

			err := call(t.Context(), c.router)
			require.Error(t, err)
			assert.True(t, targetserrors.IsClosed(err))
			assert.Equal(t, int32(1), c.calls.Load())
		})
	}
}
