/*
Copyright 2025 The Dapr Authors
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

package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"k8s.io/utils/clock"

	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/callbackstream"
	"github.com/dapr/dapr/pkg/actors/internal/placement"
	"github.com/dapr/dapr/pkg/actors/internal/reentrancystore"
	"github.com/dapr/dapr/pkg/actors/targets"
	"github.com/dapr/dapr/pkg/actors/targets/app/lock"
	"github.com/dapr/dapr/pkg/actors/targets/app/transport"
	grpctransport "github.com/dapr/dapr/pkg/actors/targets/app/transport/grpc"
	httptransport "github.com/dapr/dapr/pkg/actors/targets/app/transport/http"
	"github.com/dapr/dapr/pkg/channel"
	grpcchannel "github.com/dapr/dapr/pkg/channel/grpc"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/kit/concurrency/slice"
	"github.com/dapr/kit/events/queue"
)

type Options struct {
	ActorType  string
	AppChannel channel.AppChannel
	// CallbackStream, when set, routes callbacks over the app-initiated
	// SubscribeActorEventsAlpha1 stream. It takes precedence over the
	// AppChannel-derived transport and requires no app port.
	CallbackStream *callbackstream.Manager
	Resiliency     resiliency.Provider
	IdleTimeout    time.Duration
	clock          clock.Clock
	Reentrancy     *reentrancystore.Store
	Placement      placement.Interface
	EntityConfig   *api.EntityConfig
}

type factory struct {
	actorType    string
	transport    transport.Invoker
	resiliency   resiliency.Provider
	idlerQueue   *queue.Processor[string, *app]
	reentrancy   *reentrancystore.Store
	clock        clock.Clock
	placement    placement.Interface
	entityConfig *api.EntityConfig

	// idleTimeout is the configured max idle time for actors of this kind.
	idleTimeout time.Duration

	table sync.Map
	lock  sync.RWMutex
}

func New(opts Options) targets.Factory {
	if opts.clock == nil {
		opts.clock = clock.RealClock{}
	}

	f := &factory{
		actorType:    opts.ActorType,
		transport:    newInvoker(opts.AppChannel, opts.CallbackStream, opts.Resiliency, opts.ActorType),
		resiliency:   opts.Resiliency,
		placement:    opts.Placement,
		clock:        opts.clock,
		idleTimeout:  opts.IdleTimeout,
		reentrancy:   opts.Reentrancy,
		entityConfig: opts.EntityConfig,
	}

	f.idlerQueue = queue.NewProcessor[string, *app](queue.Options[string, *app]{
		ExecuteFn: f.handleIdleActor,
		Clock:     f.clock,
	})

	return f
}

// newInvoker picks the right transport. An explicit callback stream
// manager wins: callbacks reach the app through the app-initiated
// SubscribeActorEventsAlpha1 stream, which needs no app port or channel.
// Otherwise gRPC channels expose an ActorCallbackStream manager, and
// anything else falls through to the HTTP callback protocol.
func newInvoker(ch channel.AppChannel, mgr *callbackstream.Manager, r resiliency.Provider, actorType string) transport.Invoker {
	if mgr == nil {
		if g, ok := ch.(*grpcchannel.Channel); ok {
			mgr = g.ActorCallbackStream()
		}
	}
	if mgr != nil {
		return grpctransport.New(mgr, r, actorType)
	}
	return httptransport.New(ch, r, actorType)
}

func (f *factory) GetOrCreate(actorID string) targets.Interface {
	f.lock.RLock()
	defer f.lock.RUnlock()

	a, ok := f.table.Load(actorID)
	if !ok {
		var loaded bool
		a, loaded = f.table.LoadOrStore(actorID, f.initApp(actorID))
		if !loaded {
			f.idlerQueue.Enqueue(a.(*app))
		}
	}

	aa := a.(*app)

	return aa
}

func (f *factory) initApp(actorID string) *app {
	app := &app{
		actorID:      actorID,
		activationMD: &internalv1pb.ListStringValue{Values: []string{uuid.New().String()}},
		factory:      f,
		clock:        f.clock,
		lock: lock.New(lock.Options{
			ActorType:   f.actorType,
			ConfigStore: f.reentrancy,
		}),
	}

	app.idleAt.Store(new(f.clock.Now().Add(f.idleTimeout)))

	return app
}

func (f *factory) HaltAll(ctx context.Context) error {
	f.lock.Lock()
	defer f.lock.Unlock()
	return f.haltActors(ctx, true, func(actorID string) bool {
		return false
	})
}

// DeactivateAll halts every actor like HaltAll, without recording them as
// rebalanced: they stay hosted here and reactivate on their next call.
func (f *factory) DeactivateAll(ctx context.Context) error {
	f.lock.Lock()
	defer f.lock.Unlock()
	return f.haltActors(ctx, false, func(actorID string) bool {
		return false
	})
}

func (f *factory) HaltNonHosted(ctx context.Context, fn func(*api.LookupActorRequest) bool) error {
	f.lock.Lock()
	defer f.lock.Unlock()
	return f.haltActors(ctx, true, func(actorID string) bool {
		return fn(&api.LookupActorRequest{
			ActorType: f.actorType,
			ActorID:   actorID,
		})
	})
}

// haltActors halts the actors fn does not keep. rebalanced records each halt
// in the rebalanced actors metric.
func (f *factory) haltActors(ctx context.Context, rebalanced bool, fn func(string) bool) error {
	var wg sync.WaitGroup
	errs := slice.New[error]()

	f.table.Range(func(key, a any) bool {
		aa := a.(*app)

		if fn(aa.actorID) {
			return true
		}

		wg.Add(1)
		go func(aa *app) {
			defer wg.Done()
			errs.Append(f.halt(ctx, aa, rebalanced))
		}(aa)

		return true
	})

	wg.Wait()

	return errors.Join(errs.Slice()...)
}

// StateETags implements targets.ETagLookup.
func (f *factory) StateETags(actorID string) *targets.StateETags {
	a, ok := f.table.Load(actorID)
	if !ok {
		return nil
	}
	return &a.(*app).etags
}

func (f *factory) Exists(actorID string) bool {
	_, ok := f.table.Load(actorID)
	return ok
}

func (f *factory) Len() int {
	var count int
	f.table.Range(func(_, _ any) bool { count++; return true })
	return count
}

func (f *factory) handleIdleActor(target *app) {
	ctx, cancel, err := f.placement.Lock(context.Background(), f.actorType)
	if err != nil {
		log.Errorf("Failed to lock placement for idle actor deactivation: %s", err)
		return
	}
	defer cancel(nil)

	f.lock.Lock()
	defer f.lock.Unlock()

	log.Debugf("Actor %s is idle, deactivating", target.Key())

	if err := f.halt(ctx, target, true); err != nil {
		log.Errorf("Failed to halt actor %s: %s", target.Key(), err)
		return
	}
}

func (f *factory) halt(ctx context.Context, app *app, rebalanced bool) error {
	key := app.Key()

	if rebalanced {
		diag.DefaultMonitoring.ActorRebalanced(app.Type())
	}

	log.Debugf("Halting actor '%s'", key)

	return app.Deactivate(ctx)
}
