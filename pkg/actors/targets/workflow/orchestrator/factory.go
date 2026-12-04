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

package orchestrator

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	"github.com/dapr/dapr/pkg/actors"
	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/internal/placement"
	"github.com/dapr/dapr/pkg/actors/reminders"
	"github.com/dapr/dapr/pkg/actors/router"
	"github.com/dapr/dapr/pkg/actors/state"
	"github.com/dapr/dapr/pkg/actors/targets"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/detached"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/lock"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/messages"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/ordering"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/signing"
	"github.com/dapr/dapr/pkg/config"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/kit/concurrency/slice"
	"github.com/dapr/kit/crypto/spiffe/signer"
)

func newOrchestrator() *orchestrator {
	return &orchestrator{
		lock: lock.NewStallable(),
	}
}

type Options struct {
	AppID              string
	Namespace          string
	WorkflowActorType  string
	ActivityActorType  string
	RetentionActorType string

	Resiliency       resiliency.Provider
	Actors           actors.Interface
	Scheduler        todo.WorkflowScheduler
	EventSink        EventSink
	ActorTypeBuilder *common.ActorTypeBuilder
	RetentionPolicy  *config.WorkflowStateRetentionPolicy

	// InheritedTags names the tags of a workflow's start event that the start
	// events of its child workflows carry too. The engine starts a child with
	// none of its parent's tags, so a tag that says something about the whole
	// run, such as who started it, is lost at the first child without this.
	InheritedTags []string

	// Signer provides cryptographic signing and verification. If nil, history
	// signing is disabled.
	Signer *signer.Signer

	// MaxRequestBodySize is the gRPC server max message size in bytes. The
	// orchestrator stalls workflows whose history payload would exceed this
	// limit on the GetWorkItems stream.
	MaxRequestBodySize int

	// May be nil when the feature is disabled.
	WorkflowAccessPolicies *workflowacl.Holder

	// FastPath gates the WorkflowsFastPath preview feature capabilities as
	// one unit: the detached local wake drive (wake.go), the
	// activity-reminder elision with janitor re-dispatch (redispatch.go),
	// and the in-memory completions fold (fold.go).
	FastPath bool

	// Fallback, if set, reports whether this daprd hosts the workflow actor
	// type as a fallback host (the WorkflowsStagedOperations preview): with no
	// local executor. A fallback host serves every operation, marks its
	// responses with common.FallbackHeader so callers do not wait for the
	// instance to advance, and takes the durable reminder path for them
	// rather than the WorkflowsFastPath local drives. Nil when the feature
	// is off.
	Fallback func() bool

	// WorkflowDispatchPull marks this app's workflow turn reminders pull.
	// Activities decide their own in the activity package.
	WorkflowDispatchPull bool

	// Detached runs work that must outlive an invocation or claim context, on
	// the runtime lifetime rather than this registration's. Nil creates one
	// bounded by ctx.
	Detached *detached.Runner

	// ActivityPriority and WorkflowPriority resolve a level and weight.
	ActivityPriority func(workflowName, activityName, startLevel string, startWeight uint32) (string, uint32)
	WorkflowPriority func(workflowName, startLevel string, startWeight uint32) (string, uint32)
}

type factory struct {
	appID              string
	namespace          string
	actorType          string
	activityActorType  string
	retentionActorType string

	resiliency             resiliency.Provider
	router                 router.Interface
	reminders              reminders.Interface
	actorState             state.Interface
	placement              placement.Interface
	eventSink              EventSink
	inheritedTags          []string
	actorTypeBuilder       *common.ActorTypeBuilder
	retentionPolicy        *config.WorkflowStateRetentionPolicy
	signer                 *signer.Signer
	maxRequestBodySize     int
	workflowAccessPolicies *workflowacl.Holder

	scheduler todo.WorkflowScheduler

	deactivateCh  chan *orchestrator
	deactivateCtx context.Context

	// fastPath and the wake* fields drive the detached local wake goroutines
	// (see wake.go). wakeCtx is factory-owned rather than scoped to the
	// per-stream ctx given to New. HaltAll (which also fires on placement stream
	// churn, not only shutdown) cancels and drains the in-flight wakes, then
	// recreates the context for subsequent activations. wakeLock serializes
	// spawns against that cancel/recreate cycle so the WaitGroup Add never races
	// the Wait.
	fastPath         bool
	fallback         func() bool
	activityPriority func(workflowName, activityName, startLevel string, startWeight uint32) (string, uint32)
	workflowPriority func(workflowName, startLevel string, startWeight uint32) (string, uint32)
	wakeLock         sync.Mutex
	wakeCtx          context.Context
	wakeCancel       context.CancelFunc
	wakeWG           sync.WaitGroup

	// In-place drive retry schedule; nil selects the default jittered
	// schedule. A field only so unit tests can compress it per factory.
	driveRetryBackoffs []time.Duration

	// workflowDispatchPull marks this app's workflow turn reminders pull.
	workflowDispatchPull bool

	bgWG sync.WaitGroup

	// lockWaitSample drives 1-in-16 sampling of the lock_wait histogram: it
	// advances on every orchestrator invocation of this factory and the
	// distribution is what matters, not every observation.
	lockWaitSample atomic.Uint64

	reaperScanInterval time.Duration
	reaperIdleTTL      time.Duration

	foldWaitTimeout time.Duration

	rootCtx  context.Context
	detached *detached.Runner

	table sync.Map
	lock  sync.Mutex

	// selfCallerWarned ensures the "policy lists own appID" warning is only
	// emitted once per factory lifetime instead of on every self-call.
	selfCallerWarned atomic.Bool
}

func New(ctx context.Context, opts Options) (targets.Factory, error) {
	astate, err := opts.Actors.State(ctx)
	if err != nil {
		return nil, err
	}

	router, err := opts.Actors.Router(ctx)
	if err != nil {
		return nil, err
	}

	reminders, err := opts.Actors.Reminders(ctx)
	if err != nil {
		return nil, err
	}

	placement, err := opts.Actors.Placement(ctx)
	if err != nil {
		return nil, err
	}

	deactivateCh := make(chan *orchestrator, 1024)

	wakeCtx, wakeCancel := context.WithCancel(context.Background())

	det := opts.Detached
	if det == nil {
		det = detached.New(ctx)
	}

	reaperScanInterval := common.EnvDurationOr("DAPR_WORKFLOW_REAPER_SCAN_INTERVAL", 5*time.Second)
	reaperIdleTTL := common.EnvDurationOr("DAPR_WORKFLOW_REAPER_IDLE_TTL", max(2*common.JanitorPeriod(), time.Minute))
	foldWaitTimeout := common.EnvDurationOr("DAPR_WORKFLOW_FOLD_WAIT_TIMEOUT", 2*time.Minute)

	f := &factory{
		appID:                  opts.AppID,
		namespace:              opts.Namespace,
		actorType:              opts.WorkflowActorType,
		activityActorType:      opts.ActivityActorType,
		retentionActorType:     opts.RetentionActorType,
		resiliency:             opts.Resiliency,
		router:                 router,
		reminders:              reminders,
		actorState:             astate,
		eventSink:              opts.EventSink,
		inheritedTags:          opts.InheritedTags,
		actorTypeBuilder:       opts.ActorTypeBuilder,
		placement:              placement,
		retentionPolicy:        opts.RetentionPolicy,
		signer:                 opts.Signer,
		maxRequestBodySize:     opts.MaxRequestBodySize,
		foldWaitTimeout:        foldWaitTimeout,
		workflowAccessPolicies: opts.WorkflowAccessPolicies,
		scheduler:              opts.Scheduler,
		deactivateCh:           deactivateCh,
		fastPath:               opts.FastPath,
		fallback:               opts.Fallback,
		activityPriority:       opts.ActivityPriority,
		workflowPriority:       opts.WorkflowPriority,
		reaperScanInterval:     reaperScanInterval,
		reaperIdleTTL:          reaperIdleTTL,
		deactivateCtx:          ctx,
		wakeCtx:                wakeCtx,
		wakeCancel:             wakeCancel,
		rootCtx:                ctx,
		detached:               det,
		workflowDispatchPull:   opts.WorkflowDispatchPull,
	}

	// The worker pool and reaper are factory-lifetime: they exit when ctx, the
	// registration's context, ends. The actors backend cancels it once the
	// types are unregistered and when it stops, so neither leaks goroutines.
	// HaltAll joins them when ctx has already ended.
	for range 8 {
		f.bgWG.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case orchestrator := <-deactivateCh:
					orchestrator.Deactivate(ctx)
				}
			}
		})
	}

	f.bgWG.Go(func() {
		f.reapIdle(ctx)
	})

	return f, nil
}

func (f *factory) GetOrCreate(actorID string) targets.Interface {
	o, ok := f.table.Load(actorID)
	if !ok {
		fresh := f.initOrchestrator(newOrchestrator(), actorID)
		o, _ = f.table.LoadOrStore(actorID, fresh)
	}

	return o.(*orchestrator)
}

func (f *factory) initOrchestrator(o any, actorID string) *orchestrator {
	or := o.(*orchestrator)

	or.factory = f
	or.actorID = actorID
	or.closed.Store(false)
	or.lastActive.Store(time.Now().UnixNano())

	or.janitorAsserted.Store(false)
	or.janitorRedispatched = nil
	or.driveRunning.Store(false)
	or.driveNotify = make(chan struct{}, 1)
	or.lock.Init()

	if or.streamFns == nil {
		or.streamFns = make(map[int64]*streamFn)
	}

	// Always allocate Signing, even when f.signer is nil. The
	// attestation/sign methods on Signing are no-ops when Signer is
	// nil, but Tombstone (called from tombstoneTamperedState on a
	// load-time VerificationError) does not depend on Signer and must
	// work for unsigned workflows that hit metadata-bounds or
	// missing-key tampering.
	or.signing = &signing.Signing{
		Signer:            f.signer,
		AppID:             f.appID,
		Namespace:         f.namespace,
		ActorID:           actorID,
		ActorType:         f.actorType,
		ActivityActorType: f.activityActorType,
		Reminders:         f.reminders,
	}

	or.messages = &messages.Messages{
		AppID:                 f.appID,
		ActorID:               actorID,
		ActorType:             f.actorType,
		Router:                f.router,
		ActorTypeBuilder:      f.actorTypeBuilder,
		Signer:                f.signer,
		FailChildWorkflowTask: or.failChildWorkflowTask,
	}

	or.ordering = &ordering.Ordering{
		ActorID:      actorID,
		ActorType:    f.actorTypeBuilder.Ordering(f.appID),
		Router:       f.router,
		Detached:     f.detached,
		Save:         or.signAndSaveState,
		ArmDoneRetry: or.assertParentNotifyReminder,
	}

	// Reset the cache state to force a reload from the state store
	or.invalidateCachedState()

	return or
}

func (f *factory) HaltAll(ctx context.Context) error {
	f.lock.Lock()
	defer f.lock.Unlock()

	// Cancel detached local wake goroutines BEFORE deactivating: a wake
	// goroutine parked on an actor lock is released by the deactivation, and
	// the cancelled wakeCtx stops it from doing further work. Wait for them
	// only after the deactivation loop so neither side deadlocks.
	f.wakeLock.Lock()
	f.wakeCancel()
	f.wakeLock.Unlock()

	var wg sync.WaitGroup
	errs := slice.New[error]()

	f.table.Range(func(_, o any) bool {
		wg.Add(1)
		go func(o *orchestrator) {
			defer wg.Done()
			errs.Append(o.Deactivate(ctx))
		}(o.(*orchestrator))
		return true
	})

	wg.Wait()
	f.wakeWG.Wait()

	f.wakeLock.Lock()
	f.wakeCtx, f.wakeCancel = context.WithCancel(context.Background())
	f.wakeLock.Unlock()

	if f.rootCtx.Err() != nil {
		f.bgWG.Wait()
	}

	return errors.Join(errs.Slice()...)
}

// DeactivateAll halts every actor as HaltAll does. HaltAll records no
// rebalance and leaves the factory serving, so it is also how this factory
// deactivates the actors of a type which stays hosted.
func (f *factory) DeactivateAll(ctx context.Context) error {
	return f.HaltAll(ctx)
}

// CancelWakes cancels the detached local wakes as HaltAll does, without
// deactivating the actors, for a daprd turning into a fallback host in place.
// It has no local executor left to drive them, and a wake parked in a stall
// hold would keep its actor's turn until the wake times out, failing every
// janitor delivery meanwhile. The janitor drives what they leave once a
// daprd has an executor.
func (f *factory) CancelWakes() {
	f.lock.Lock()
	defer f.lock.Unlock()

	f.wakeLock.Lock()
	defer f.wakeLock.Unlock()
	f.wakeCancel()
	f.wakeCtx, f.wakeCancel = context.WithCancel(context.Background())
}

func (f *factory) HaltNonHosted(ctx context.Context, fn func(*api.LookupActorRequest) bool) error {
	f.lock.Lock()
	defer f.lock.Unlock()

	var wg sync.WaitGroup
	errs := slice.New[error]()

	f.table.Range(func(key, o any) bool {
		oo := o.(*orchestrator)
		if fn(&api.LookupActorRequest{
			ActorType: f.actorType,
			ActorID:   oo.actorID,
		}) {
			return true
		}

		wg.Add(1)
		go func(o *orchestrator) {
			defer wg.Done()
			errs.Append(o.Deactivate(ctx))
		}(oo)
		return true
	})

	wg.Wait()

	return errors.Join(errs.Slice()...)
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

func (f *factory) deactivate(orchestrator *orchestrator) {
	if !orchestrator.closed.CompareAndSwap(false, true) {
		return
	}

	select {
	case f.deactivateCh <- orchestrator:
	case <-f.deactivateCtx.Done():
	}
}

func (f *factory) reapIdle(ctx context.Context) {
	t := time.NewTicker(f.reaperScanInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cutoff := time.Now().Add(-f.reaperIdleTTL).UnixNano()
		f.table.Range(func(_, v any) bool {
			o, ok := v.(*orchestrator)
			if !ok {
				return true
			}
			// driveRunning actors are mid-drive by definition; their lastActive is
			// refreshed on the next lock acquisition.
			if o.lastActive.Load() < cutoff && !o.driveRunning.Load() && o.inTurn.Load() == 0 {
				log.Debugf("Workflow actor '%s': reaping idle actor", o.actorID)
				f.deactivate(o)
			}
			return true
		})
	}
}
