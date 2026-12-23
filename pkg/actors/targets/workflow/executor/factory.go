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

package executor

import (
	"context"
	"sync"
	"time"

	"github.com/dapr/dapr/pkg/actors"
	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/internal/placement"
	"github.com/dapr/dapr/pkg/actors/targets"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/lock"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
)

func newExecutor() *executor {
	return &executor{
		lock: lock.New(),
	}
}

type Options struct {
	Actors actors.Interface

	ActorType string

	// Pending is the process-local completion rendezvous shared with the
	// cluster tasks backend. Completions arriving at this actor are
	// delivered into it when the waiter is registered on this host.
	Pending *pending.Pending

	// Durables hands a completion delivered into Pending the Durable of the
	// work item its result ended in, so the completion is answered once the
	// result is saved. Optional.
	Durables *todo.Durables

	// Reports, when set, saves an activity result that reaches an executor
	// actor with no waiter for it; see completeUnwaited. Nil keeps such a
	// result parked in memory only, as daprds that predate it do.
	Reports *report.Store

	// OnHaltNonHosted, when set, is called on every placement change with
	// the predicate of the actors this daprd still hosts.
	OnHaltNonHosted func(hosted func(*api.LookupActorRequest) bool)

	// OnHaltAll, when set, is called when every actor of the type halts
	// because this daprd lost its placement connection.
	OnHaltAll func()

	// PredatesDispatch, when set, reports whether an activity result
	// received at the given time predates dispatch, the dispatch a pending
	// waiter was registered for, by more than the clock skew allowed. It
	// runs under the pending map's lock.
	PredatesDispatch func(dispatch any, received time.Time) bool
}

type factory struct {
	actorType string

	actors       actors.Interface
	placement    placement.Interface
	deactivateCh chan *executor
	pending      *pending.Pending
	durables     *todo.Durables
	reports      *report.Store
	onHalt       func(func(*api.LookupActorRequest) bool)
	onHaltAll    func()
	// predatesDispatch is Options.PredatesDispatch.
	predatesDispatch func(dispatch any, received time.Time) bool

	table sync.Map
	lock  sync.Mutex
}

func New(ctx context.Context, opts Options) (targets.Factory, error) {
	placement, err := opts.Actors.Placement(ctx)
	if err != nil {
		return nil, err
	}

	// The worker exits with ctx: a factory is built on every registration of
	// the workflow actor types. Actors still queued stay in the table until
	// HaltAll or HaltNonHosted reaps them.
	deactivateCh := make(chan *executor, 100)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case executor := <-deactivateCh:
				executor.Deactivate(ctx)
			}
		}
	}()

	return &factory{
		actorType:    opts.ActorType,
		actors:       opts.Actors,
		placement:    placement,
		deactivateCh: deactivateCh,
		pending:      opts.Pending,
		durables:     opts.Durables,
		reports:      opts.Reports,
		onHalt:       opts.OnHaltNonHosted,
		onHaltAll:    opts.OnHaltAll,

		predatesDispatch: opts.PredatesDispatch,
	}, nil
}

func (f *factory) GetOrCreate(actorID string) targets.Interface {
	a, ok := f.table.Load(actorID)
	if !ok {
		fresh := f.initExecutor(newExecutor(), actorID)
		a, _ = f.table.LoadOrStore(actorID, fresh)
	}

	return a.(*executor)
}

func (f *factory) initExecutor(a any, actorID string) *executor {
	act := a.(*executor)

	act.factory = f
	act.actorID = actorID

	act.closed.Store(false)
	act.cancelClosed.Store(false)
	act.completeCh = make(chan *internalsv1pb.InternalInvokeResponse, 1)
	act.slotFreed = make(chan struct{})
	act.cancelCh = make(chan struct{})
	act.closeCh = make(chan struct{})
	act.watchLock = make(chan struct{}, 1)
	act.nudged = make(chan struct{})
	act.nudgeGen = 0
	act.lastReport = report.Report{}
	act.lastTokenless = false
	act.nudgeWatchers = 0
	act.waiting = nil
	act.taken = nil
	act.legacyWatch = 0

	return act
}

func (f *factory) HaltAll(ctx context.Context) error {
	// Only a halt on the loss of placement can hide a move of a key: a
	// re-registration of the type, a DeactivateAll or a shutdown halts with
	// placement in place, and any move then comes to HaltNonHosted.
	if f.onHaltAll != nil && (f.placement == nil || !f.placement.Ready()) {
		f.onHaltAll()
	}

	f.lock.Lock()
	defer f.lock.Unlock()

	f.table.Range(func(key, val any) bool {
		val.(*executor).halt(ctx)
		return true
	})
	f.table.Clear()
	return nil
}

// DeactivateAll halts every actor as HaltAll does. HaltAll records no
// rebalance and leaves the factory serving, so it is also how this factory
// deactivates the actors of a type which stays hosted.
func (f *factory) DeactivateAll(ctx context.Context) error {
	return f.HaltAll(ctx)
}

func (f *factory) HaltNonHosted(ctx context.Context, fn func(*api.LookupActorRequest) bool) error {
	if f.onHalt != nil {
		f.onHalt(fn)
	}

	f.lock.Lock()
	defer f.lock.Unlock()

	f.table.Range(func(key, val any) bool {
		if !fn(&api.LookupActorRequest{
			ActorType: f.actorType,
			ActorID:   key.(string),
		}) {
			val.(*executor).halt(ctx)
			// Only this actor: the halt's forward can already have created
			// a fresh actor for the key when the key resolves back here.
			f.table.CompareAndDelete(key, val)
		}
		return true
	})
	return nil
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
