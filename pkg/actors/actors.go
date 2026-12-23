/*
Copyright 2021 The Dapr Authors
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

package actors

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/utils/clock"

	"github.com/dapr/kit/concurrency"
	"github.com/dapr/kit/logger"
	"github.com/dapr/kit/ptr"

	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/hostconfig"
	"github.com/dapr/dapr/pkg/actors/internal/placement"
	"github.com/dapr/dapr/pkg/actors/internal/reentrancystore"
	"github.com/dapr/dapr/pkg/actors/internal/scheduler"
	internaltimers "github.com/dapr/dapr/pkg/actors/internal/timers"
	"github.com/dapr/dapr/pkg/actors/internal/timers/inmemory"
	"github.com/dapr/dapr/pkg/actors/reminders"
	"github.com/dapr/dapr/pkg/actors/reserved"
	"github.com/dapr/dapr/pkg/actors/router"
	actorstate "github.com/dapr/dapr/pkg/actors/state"
	"github.com/dapr/dapr/pkg/actors/table"
	"github.com/dapr/dapr/pkg/actors/targets/app"
	"github.com/dapr/dapr/pkg/actors/timers"
	"github.com/dapr/dapr/pkg/api/grpc/manager"
	grpcchannel "github.com/dapr/dapr/pkg/channel/grpc"
	"github.com/dapr/dapr/pkg/healthz"
	"github.com/dapr/dapr/pkg/messages"
	"github.com/dapr/dapr/pkg/modes"
	runtimev1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	schedclient "github.com/dapr/dapr/pkg/runtime/scheduler/client"
	"github.com/dapr/dapr/pkg/runtime/scheduler/leadership"
	"github.com/dapr/dapr/pkg/security"
)

var log = logger.NewLogger("dapr.runtime.actor")

// ErrCallbackStreamWithHTTPActors is returned when an app attempts to register
// actors over the callback stream while actor types are already hosted over a
// non-gRPC (HTTP) app channel.
var ErrCallbackStreamWithHTTPActors = errors.New("actor callback streaming cannot be used when actors are hosted over an HTTP app channel")

type Options struct {
	AppID              string
	Namespace          string
	Port               int
	PlacementAddresses []string
	HealthEndpoint     string
	Resiliency         resiliency.Provider
	Security           security.Handler
	Healthz            healthz.Healthz
	CompStore          *compstore.ComponentStore
	// TODO: @joshvanl Remove in Dapr 1.12 when ActorStateTTL is finalized.
	StateTTLEnabled    bool
	MaxRequestBodySize int
	Mode               modes.DaprMode

	// ActorStateStores maps an actor type to the name of the state store
	// bound to it, from the configuration's spec.actors.stateStores. Actor
	// types not listed use the default actor state store.
	ActorStateStores map[string]string

	// DisseminationTimeout is the daprd-side timeout for a placement
	// LOCK -> UPDATE -> UNLOCK round.
	DisseminationTimeout time.Duration

	PlacementStartupTimeout time.Duration

	// SchedulerPlacementEnabled means a scheduler address is configured.
	// Whether placement is actually served by it is the control plane's
	// decision, read from the WatchHosts advertisement on startup. Actors
	// are enabled even without placement addresses when set.
	SchedulerPlacementEnabled bool
}

type InitOptions struct {
	Hostname          string
	GRPC              *manager.Manager
	SchedulerClient   schedulerv1pb.SchedulerClient
	SchedulerReloader schedclient.Reloader

	// SchedulerLeadership tracks the scheduler placement leader, used by the
	// placement client when SchedulerPlacementEnabled is set.
	SchedulerLeadership *leadership.Leadership
}

// Interface is the main runtime for the actors subsystem.
//
//nolint:interfacebloat
type Interface interface {
	Init(InitOptions) error
	Run(context.Context) error
	Router(context.Context) (router.Interface, error)
	Table(context.Context) (table.Interface, error)
	State(context.Context) (actorstate.Interface, error)
	Timers(context.Context) (timers.Interface, error)
	Reminders(context.Context) (reminders.Interface, error)
	Placement(context.Context) (placement.Interface, error)
	RuntimeStatus() *runtimev1pb.ActorRuntime

	// StateStoreResolver returns the resolver of the state store which holds
	// each actor type's state. It is usable before the runtime is ready, and
	// looks up the stores on every call.
	StateStoreResolver() actorstate.StoreResolver

	RegisterHosted(context.Context, hostconfig.Config) error
	UnRegisterHosted(ctx context.Context, actorTypes ...string) error
	WaitForRegisteredHosts(ctx context.Context) error

	// OnActorStateStoreChanged notifies the actor runtime that the actor
	// state store was added, removed, or replaced in the component store.
	// Non-blocking and safe to call at any point in the runtime lifecycle.
	OnActorStateStoreChanged()
}

type actors struct {
	appID              string
	namespace          string
	port               int
	placementAddresses []string
	healthEndpoint     string
	resiliency         resiliency.Provider
	security           security.Handler
	healthz            healthz.Healthz
	compStore          *compstore.ComponentStore
	// TODO: @joshvanl Remove in Dapr 1.12 when ActorStateTTL is finalized.
	stateTTLEnabled           bool
	maxRequestBodySize        int
	disseminationTimeout      time.Duration
	placementStartupTimeout   time.Duration
	schedulerPlacementEnabled bool

	reminders       reminders.Interface
	table           table.Interface
	placement       placement.Interface
	router          router.Interface
	timerStorage    internaltimers.Storage
	timers          timers.Interface
	scheduler       scheduler.Interface
	state           actorstate.Interface
	stateResolver   *actorstate.Resolver
	reentrancyStore *reentrancystore.Store

	disabled   *atomic.Pointer[error]
	readyCh    chan struct{}
	initDoneCh chan struct{}
	closedCh   chan struct{}

	registerDoneCh   chan struct{}
	registerDoneLock sync.RWMutex

	// storeKickCh coalesces actor state store change notifications; the
	// converge runner in Run drains it and reconciles hosting against the
	// component store. hostingRev, hostingActive, and hostingName are only
	// touched by Init and the converge runner.
	storeKickCh   chan struct{}
	hostingRev    uint64
	hostingActive bool
	hostingName   string
	// boundStores holds each bound state store as last seen by the converge
	// runner. Like the hosting fields, it is only touched by Init and the
	// converge runner.
	boundStores map[string]boundStore
	// unhostedLogged holds the bound actor types already logged as not
	// hosted by this app, so each is logged once per process.
	unhostedLogged sync.Map

	// hostedLock serializes non-gRPC (HTTP) vs callback-stream ownership checks,
	// ownership-map updates, in-memory table attach/detach, and readiness-channel
	// transitions. Synchronous factory draining (deactivation callbacks) always
	// runs outside hostedLock via the closures returned by AttachActorTypes and
	// DetachActorTypes.
	// channelHostedTypes tracks actor types registered over an HTTP app channel.
	// streamHostedRefs ref-counts actor types registered over callback streams
	// on an HTTP app channel so closing an older stream preserves a newer
	// stream's registration.
	hostedLock         sync.Mutex
	channelHostedTypes map[string]struct{}
	streamHostedRefs   map[string]int

	clock clock.Clock
	mode  modes.DaprMode
}

// New create a new actors runtime with given config.
func New(opts Options) Interface {
	var disabled atomic.Pointer[error]
	noPlacementAddresses := len(opts.PlacementAddresses) == 0 ||
		(len(opts.PlacementAddresses) == 1 && strings.TrimSpace(strings.Trim(opts.PlacementAddresses[0], `"'`)) == "")
	if noPlacementAddresses && !opts.SchedulerPlacementEnabled {
		var err error = messages.ErrActorNoPlacement
		log.Warnf("Actor runtime disabled: %s. Actors and Workflow APIs will be unavailable. Configure a placement address, or a scheduler address if the scheduler serves actor placement", err)
		disabled.Store(&err)
	}

	return &actors{
		appID:              opts.AppID,
		namespace:          opts.Namespace,
		port:               opts.Port,
		placementAddresses: opts.PlacementAddresses,
		healthEndpoint:     opts.HealthEndpoint,
		resiliency:         opts.Resiliency,
		security:           opts.Security,
		compStore:          opts.CompStore,
		stateResolver: actorstate.NewResolver(actorstate.ResolverOptions{
			Stores:   opts.CompStore,
			Bindings: opts.ActorStateStores,
		}),
		stateTTLEnabled:           opts.StateTTLEnabled,
		clock:                     clock.RealClock{},
		disabled:                  &disabled,
		healthz:                   opts.Healthz,
		readyCh:                   make(chan struct{}),
		closedCh:                  make(chan struct{}),
		initDoneCh:                make(chan struct{}),
		registerDoneCh:            make(chan struct{}),
		storeKickCh:               make(chan struct{}, 1),
		maxRequestBodySize:        opts.MaxRequestBodySize,
		mode:                      opts.Mode,
		disseminationTimeout:      opts.DisseminationTimeout,
		placementStartupTimeout:   opts.PlacementStartupTimeout,
		schedulerPlacementEnabled: opts.SchedulerPlacementEnabled,
		reentrancyStore:           reentrancystore.New(),
	}
}

// warnUnusableStateStores logs a warning, sorted by actor type, for each
// actor type whose bound state store cannot serve actor state, with the error
// state operations will return: the store is not loaded, or lacks the ETag or
// transactional feature. It is not fatal: the store may be loaded or replaced
// later through hot reload. With actorTypes, only those actor types are
// checked.
func warnUnusableStateStores(l logger.Logger, r *actorstate.Resolver, actorTypes ...string) {
	unusable := r.Unusable()
	for _, actorType := range slices.Sorted(maps.Keys(unusable)) {
		if len(actorTypes) > 0 && !slices.Contains(actorTypes, actorType) {
			continue
		}
		err := unusable[actorType]
		msg := err.Error()
		// Log the message of an API error without its gRPC code.
		var apiErr messages.APIError
		if errors.As(err, &apiErr) {
			msg = apiErr.Message()
		}
		l.Warnf("State operations of actor type %s will fail: %s", actorType, msg)
	}
}

// logUnhostedBindings logs, sorted by actor type, each bound actor type that
// this app does not host, at most once per outcome recorded in logged.
// That is a valid setup when apps share a Configuration, so it is logged at
// info level. When a hosted actor type differs from it only in case, the
// binding is likely a typo, as actor types are case-sensitive, so that is
// logged as a warning naming the hosted type.
func logUnhostedBindings(l logger.Logger, logged *sync.Map, bindings map[string]string, hosted []string) {
	for _, actorType := range slices.Sorted(maps.Keys(bindings)) {
		// The internal workflow actor types are hosted only while a workflow
		// worker is connected, so not hosting them is their normal state.
		if slices.Contains(hosted, actorType) || reserved.IsInternalActorType(actorType) {
			continue
		}
		// The two outcomes are recorded under different keys, so that an
		// earlier info log does not hide the warning when the app registers
		// the type which differs in case later.
		idx := slices.IndexFunc(hosted, func(h string) bool { return strings.EqualFold(h, actorType) })
		key := actorType
		if idx >= 0 {
			key += "/" + hosted[idx]
		}
		if _, ok := logged.LoadOrStore(key, struct{}{}); ok {
			continue
		}
		if idx >= 0 {
			l.Warnf("Actor type %s is bound to state store %s, but this app does not host it; did you mean %s? Actor types are case-sensitive", actorType, bindings[actorType], hosted[idx])
			continue
		}
		l.Infof("Actor type %s is bound to state store %s, but this app does not host it; actor state calls this app makes for that type use the bound store", actorType, bindings[actorType])
	}
}

func (a *actors) Init(opts InitOptions) error {
	defer close(a.initDoneCh)

	if a.disabled.Load() != nil {
		return nil
	}

	_, a.hostingName, a.hostingRev, a.hostingActive = a.compStore.GetStateStoreActorWithRevision()
	a.boundStores = a.currentBoundStores()
	if !a.hostingActive {
		log.Info("Actor state store not configured - actor hosting disabled until one is configured, but invocation enabled")
	}
	warnUnusableStateStores(log, a.stateResolver)

	a.table = table.New(table.Options{
		ReentrancyStore: a.reentrancyStore,
		StartSuspended:  !a.hostingActive,
		Timers:          func() internaltimers.Storage { return a.timerStorage },
	})

	a.scheduler = scheduler.New(scheduler.Options{
		Namespace: a.namespace,
		AppID:     a.appID,
		Client:    opts.SchedulerClient,
		Table:     a.table,
	})
	a.reminders = reminders.New(reminders.Options{
		Scheduler: a.scheduler,
		Table:     a.table,
	})

	var err error
	a.placement, err = placement.New(placement.Options{
		AppID:                   a.appID,
		Addresses:               a.placementAddresses,
		Security:                a.security,
		Table:                   a.table,
		Namespace:               a.namespace,
		Hostname:                opts.Hostname,
		Port:                    a.port,
		Healthz:                 a.healthz,
		Mode:                    a.mode,
		Scheduler:               opts.SchedulerReloader,
		DisseminationTimeout:    a.disseminationTimeout,
		PlacementStartupTimeout: a.placementStartupTimeout,
		SchedulerPlacement:      a.schedulerPlacementEnabled,
		SchedulerLeadership:     opts.SchedulerLeadership,
	})
	if err != nil {
		return err
	}

	// The state facade is always constructed; it resolves each actor type's
	// state store (its bound store, or the default actor state store) from
	// the component store on every call, so stores can be hot reloaded at
	// any point in the runtime's lifetime.
	a.state = actorstate.New(actorstate.Options{
		AppID:           a.appID,
		StoreResolver:   a.stateResolver,
		Resiliency:      a.resiliency,
		StateTTLEnabled: a.stateTTLEnabled,
		Table:           a.table,
		Placement:       a.placement,
	})

	a.router = router.New(router.Options{
		Namespace:          a.namespace,
		AppID:              a.appID,
		Placement:          a.placement,
		GRPC:               opts.GRPC,
		Table:              a.table,
		Resiliency:         a.resiliency,
		Reminders:          a.reminders,
		MaxRequestBodySize: a.maxRequestBodySize,
	})

	a.timerStorage = inmemory.New(inmemory.Options{
		Router: a.router,
	})
	a.timers = timers.New(timers.Options{
		Storage:   a.timerStorage,
		Table:     a.table,
		Placement: a.placement,
	})

	return nil
}

func (a *actors) Run(ctx context.Context) error {
	defer close(a.closedCh)

	if a.disabled.Load() == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.initDoneCh:
		}
	}

	close(a.readyCh)

	if err := a.disabled.Load(); err != nil {
		log.Infof("Actor runtime disabled: %s", *err)
		<-ctx.Done()
		return nil
	}

	log.Info("Actor runtime started")

	mngr := concurrency.NewRunnerCloserManager(log, nil,
		a.router.Run,
		func(ctx context.Context) error {
			// Only wait for host registration before starting the placement client,
			// since registering Actor host types is dependent on the Actor state
			// store being configured.
			if _, _, ok := a.compStore.GetStateStoreActor(); ok {
				select {
				case <-a.registerDoneCh:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return a.placement.Run(ctx)
		},
		func(ctx context.Context) error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-a.storeKickCh:
				}
				a.convergeHosting(ctx)
				a.convergeBoundStores(ctx)
			}
		},
		func(ctx context.Context) error {
			<-ctx.Done()
			log.Info("Actor runtime shutting down")
			return nil
		},
	)

	if err := mngr.AddCloser(
		a.table,
		a.timerStorage,
	); err != nil {
		return err
	}

	defer log.Info("Actor runtime stopped")
	return mngr.Run(ctx)
}

func (a *actors) Router(ctx context.Context) (router.Interface, error) {
	if err := a.waitForReady(ctx); err != nil {
		return nil, err
	}

	return a.router, nil
}

func (a *actors) Table(ctx context.Context) (table.Interface, error) {
	if err := a.waitForReady(ctx); err != nil {
		return nil, err
	}

	return a.table, nil
}

func (a *actors) State(ctx context.Context) (actorstate.Interface, error) {
	if err := a.waitForReady(ctx); err != nil {
		return nil, err
	}

	return a.state, nil
}

func (a *actors) Placement(ctx context.Context) (placement.Interface, error) {
	if err := a.waitForReady(ctx); err != nil {
		return nil, err
	}

	return a.placement, nil
}

func (a *actors) Timers(ctx context.Context) (timers.Interface, error) {
	if err := a.waitForReady(ctx); err != nil {
		return nil, err
	}

	return a.timers, nil
}

func (a *actors) Reminders(ctx context.Context) (reminders.Interface, error) {
	if err := a.waitForReady(ctx); err != nil {
		return nil, err
	}

	if a.reminders == nil {
		return nil, messages.ErrActorRuntimeNotFound
	}

	return a.reminders, nil
}

func (a *actors) waitForReady(ctx context.Context) error {
	if err := a.disabled.Load(); err != nil {
		return *err
	}

	// A closed or ready runtime must not lose to a done ctx. The select below
	// picks at random among ready cases, and its ctx case reports
	// ErrActorRuntimeNotFound for a runtime that is ready.
	select {
	case <-a.closedCh:
		return messages.ErrActorRuntimeClosed
	default:
	}
	select {
	case <-a.readyCh:
		if err := a.disabled.Load(); err != nil {
			return *err
		}
		return nil
	default:
	}

	select {
	case <-a.closedCh:
		return messages.ErrActorRuntimeClosed
	case <-a.readyCh:
		if err := a.disabled.Load(); err != nil {
			return *err
		}
		return nil
	case <-ctx.Done():
		return messages.ErrActorRuntimeNotFound
	}
}

func (a *actors) RegisterHosted(ctx context.Context, cfg hostconfig.Config) error {
	defer func() {
		a.registerDoneLock.Lock()
		select {
		case <-a.registerDoneCh:
		default:
			close(a.registerDoneCh)
		}
		a.registerDoneLock.Unlock()
	}()

	if a.disabled.Load() != nil {
		return nil
	}

	// Wait until Init has populated a.table. The API gRPC server starts
	// before initActors runs (see pkg/runtime/runtime.go), so callers
	// arriving via SubscribeActorEventsAlpha1 can otherwise race ahead of
	// Init and dereference a nil table.
	if err := a.waitForReady(ctx); err != nil {
		return err
	}

	if a.disabled.Load() != nil {
		return nil
	}

	isNonGRPC := false
	if cfg.AppChannel != nil {
		_, isGRPC := cfg.AppChannel.(*grpcchannel.Channel)
		isNonGRPC = !isGRPC
	}
	if isNonGRPC {
		a.hostedLock.Lock()
		conflict := (cfg.CallbackStream != nil && len(a.channelHostedTypes) > 0) ||
			(cfg.CallbackStream == nil && len(cfg.HostedActorTypes) > 0 && len(a.streamHostedRefs) > 0)
		a.hostedLock.Unlock()
		if conflict {
			return ErrCallbackStreamWithHTTPActors
		}
	}

	if len(cfg.HostedActorTypes) == 0 {
		return nil
	}

	entityConfigs := make(map[string]api.EntityConfig)
	for _, entityConfg := range cfg.EntityConfigs {
		config := api.TranslateEntityConfig(entityConfg, a.disseminationTimeout)
		for _, entity := range entityConfg.Entities {
			var found bool
			if slices.Contains(cfg.HostedActorTypes, entity) {
				entityConfigs[entity] = config
				found = true
			}

			if !found {
				log.Warnf("Configuration specified for non-hosted actor type: %s", entity)
			}
		}
	}

	drainOngoingCallTimeout := api.DefaultOngoingCallTimeout
	if len(cfg.DrainOngoingCallTimeout) > 0 {
		var err error
		drainOngoingCallTimeout, err = time.ParseDuration(cfg.DrainOngoingCallTimeout)
		if err != nil {
			return fmt.Errorf("failed to parse drain ongoing call timeout: %s", err)
		}
		drainOngoingCallTimeout = api.ClampDrainOngoingCallTimeout(drainOngoingCallTimeout, a.disseminationTimeout, "global config")
	}

	idleTimeout := api.DefaultIdleTimeout
	if len(cfg.DefaultIdleTimeout) > 0 {
		var err error
		idleTimeout, err = time.ParseDuration(cfg.DefaultIdleTimeout)
		if err != nil {
			return fmt.Errorf("failed to parse default actor idle timeout: %s", err)
		}
	}

	reentrancy := cfg.Reentrancy
	if reentrancy.MaxStackDepth == nil {
		reentrancy.MaxStackDepth = ptr.Of(api.DefaultReentrancyStackLimit)
	}

	factories := make([]table.ActorTypeFactory, 0, len(cfg.HostedActorTypes))
	for _, actorType := range cfg.HostedActorTypes {
		idleTimeout := idleTimeout
		reentrancy := reentrancy
		if c, ok := entityConfigs[actorType]; ok {
			idleTimeout = c.ActorIdleTimeout
			reentrancy = c.ReentrancyConfig
		}

		factories = append(factories, table.ActorTypeFactory{
			Type:       actorType,
			Reentrancy: reentrancy,
			Factory: app.New(app.Options{
				ActorType:      actorType,
				AppChannel:     cfg.AppChannel,
				CallbackStream: cfg.CallbackStream,
				Resiliency:     a.resiliency,
				IdleTimeout:    idleTimeout,
				Reentrancy:     a.reentrancyStore,
				Placement:      a.placement,
			}),
		})
	}

	log.Infof("Registering hosted actors: %v", cfg.HostedActorTypes)
	tableOpts := table.RegisterActorTypeOptions{
		Factories: factories,
		HostOptions: &table.ActorHostOptions{
			EntityConfigs: entityConfigs,
		},
	}
	var waitHalt func()
	if isNonGRPC {
		// Check ownership, install factories in memory, record ownership, and
		// mark registration ready atomically under hostedLock. Deactivation
		// callbacks for replaced factories run in waitHalt after unlocking.
		a.hostedLock.Lock()
		if (cfg.CallbackStream != nil && len(a.channelHostedTypes) > 0) ||
			(cfg.CallbackStream == nil && len(a.streamHostedRefs) > 0) {
			a.hostedLock.Unlock()
			return ErrCallbackStreamWithHTTPActors
		}
		waitHalt = a.table.AttachActorTypes(tableOpts)
		if cfg.CallbackStream == nil {
			if a.channelHostedTypes == nil {
				a.channelHostedTypes = make(map[string]struct{}, len(cfg.HostedActorTypes))
			}
			for _, actorType := range cfg.HostedActorTypes {
				a.channelHostedTypes[actorType] = struct{}{}
			}
		} else {
			if a.streamHostedRefs == nil {
				a.streamHostedRefs = make(map[string]int, len(cfg.HostedActorTypes))
			}
			for _, actorType := range cfg.HostedActorTypes {
				a.streamHostedRefs[actorType]++
			}
		}
		a.registerDoneLock.Lock()
		select {
		case <-a.registerDoneCh:
		default:
			close(a.registerDoneCh)
		}
		a.registerDoneLock.Unlock()
		a.hostedLock.Unlock()
		waitHalt()
	} else {
		a.table.RegisterActorTypes(tableOpts)
	}
	// Registered, not Types: Types is empty while hosting is suspended, for
	// example until a default actor state store is loaded.
	logUnhostedBindings(log, &a.unhostedLogged, a.stateResolver.Bindings(), a.table.Registered())

	// Update the placement service with the drain settings so that during
	// dissemination, in-flight actor calls are given the configured time to
	// complete before being forcefully cancelled.
	a.placement.SetDrainOngoingCallTimeout(cfg.DrainRebalancedActors, &drainOngoingCallTimeout)

	var entityDrainTimeouts map[string]time.Duration
	for actorType, c := range entityConfigs {
		if c.DrainOngoingCallTimeout == nil {
			continue
		}
		if entityDrainTimeouts == nil {
			entityDrainTimeouts = make(map[string]time.Duration)
		}
		entityDrainTimeouts[actorType] = *c.DrainOngoingCallTimeout
	}
	a.placement.SetEntityDrainOngoingCallTimeouts(entityDrainTimeouts)

	return nil
}

func (a *actors) UnRegisterHosted(ctx context.Context, actorTypes ...string) error {
	if len(actorTypes) == 0 {
		return nil
	}

	if a.disabled.Load() != nil {
		return nil
	}

	if err := a.waitForReady(ctx); err != nil {
		return err
	}

	if a.disabled.Load() != nil {
		return nil
	}

	a.hostedLock.Lock()
	toUnregister := make([]string, 0, len(actorTypes))
	for _, actorType := range actorTypes {
		if _, ok := a.channelHostedTypes[actorType]; ok {
			delete(a.channelHostedTypes, actorType)
			toUnregister = append(toUnregister, actorType)
			continue
		}
		if count, ok := a.streamHostedRefs[actorType]; ok {
			if count > 1 {
				a.streamHostedRefs[actorType] = count - 1
				continue
			}
			delete(a.streamHostedRefs, actorType)
			toUnregister = append(toUnregister, actorType)
			continue
		}
		toUnregister = append(toUnregister, actorType)
	}
	var haltDetached func() error
	if len(toUnregister) > 0 {
		// Detach from the table atomically with ownership release so a newer
		// stream registering the same type after unlocking cannot have its
		// replacement factory removed by this cleanup. Callback draining runs
		// outside hostedLock.
		haltDetached = a.table.DetachActorTypes(toUnregister...)
		stillHosted := len(a.channelHostedTypes) > 0 || len(a.streamHostedRefs) > 0
		if !stillHosted {
			a.registerDoneLock.Lock()
			a.registerDoneCh = make(chan struct{})
			a.registerDoneLock.Unlock()
		}
	}
	a.hostedLock.Unlock()

	if haltDetached != nil {
		_ = haltDetached()
	}

	return nil
}

func (a *actors) WaitForRegisteredHosts(ctx context.Context) error {
	if err := a.disabled.Load(); err != nil {
		return *err
	}

	a.registerDoneLock.RLock()
	rch := a.registerDoneCh
	a.registerDoneLock.RUnlock()

	select {
	case <-rch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *actors) OnActorStateStoreChanged() {
	select {
	case a.storeKickCh <- struct{}{}:
	default:
	}
}

// convergeHosting reconciles actor hosting with the current actor state
// store: hosting is suspended when the store is removed and resumed when one
// is configured. A same-name update (for example a hot reload picking up a
// rotated secret) swaps the store instance in place without draining: the
// data path resolves the store from the component store on every call, so
// hosted actors continue uninterrupted against the same backing store.
// Draining is reserved for the store being removed, unmarked, or replaced by
// a different component.
func (a *actors) convergeHosting(ctx context.Context) {
	_, name, rev, ok := a.compStore.GetStateStoreActorWithRevision()
	if rev == a.hostingRev {
		return
	}
	a.hostingRev = rev

	if ok && a.hostingActive && name == a.hostingName {
		log.Infof("Actor state store %s updated - actor hosting continues", name)
		return
	}

	if a.hostingActive {
		log.Info("Actor state store removed or replaced - draining hosted actors")
		if err := a.table.SuspendHosting(ctx); err != nil {
			log.Errorf("Error draining hosted actors after actor state store change: %s", err)
		}
	}

	if ok {
		log.Infof("Actor state store %s configured - enabling actor hosting", name)
		a.table.ResumeHosting()
	}

	a.hostingActive = ok
	a.hostingName = name
}

// boundStore is a bound state store as last seen by the converge runner.
type boundStore struct {
	rev    uint64
	loaded bool
}

// convergeBoundStores deactivates the actors of the hosted actor types bound
// to a state store that was removed or reloaded since the last call. Unlike the
// default actor state store, a same-name reload is not assumed to keep the
// same data: the actors' in-memory state, and any state an SDK caches, may no
// longer match the store, so they are deactivated and reactivated on demand
// against it. A store that was not loaded and is added deactivates nothing:
// no state call of its actor types succeeded before, so nothing is stale.
// In-flight calls of those types drain with the configured timeout first,
// while their new calls wait, and the actors' timers are deleted. An in-flight
// call can still save its state, against the store as it is now, and
// complete. Hosting itself is unaffected, and other actor types are served
// during the drain.
func (a *actors) convergeBoundStores(ctx context.Context) {
	previous, current := a.boundStores, a.currentBoundStores()
	a.boundStores = current

	// Only the actor types this sidecar hosts have actors to deactivate. A
	// sidecar which only calls a bound type keeps its calls to the host.
	registered := a.table.Registered()

	var changed, halt []string
	for _, bound := range a.stateResolver.BoundStores() {
		storeName, actorTypes := bound.Name, bound.ActorTypes
		was, now := previous[storeName], current[storeName]
		if was == now || (!was.loaded && !now.loaded) {
			continue
		}
		changed = append(changed, actorTypes...)

		if !was.loaded {
			log.Infof("Bound actor state store %s added - actor types %v now use it", storeName, actorTypes)
			continue
		}

		hosted := slices.DeleteFunc(slices.Clone(actorTypes), func(actorType string) bool {
			return !slices.Contains(registered, actorType)
		})
		change := "reloaded"
		if !now.loaded {
			change = "removed"
		}
		switch {
		case len(hosted) == 0:
			log.Infof("Bound actor state store %s %s - this app hosts none of its actor types %v", storeName, change, actorTypes)
		case !now.loaded:
			log.Warnf("Bound actor state store %s removed - deactivating actors of types %v", storeName, hosted)
		default:
			log.Infof("Bound actor state store %s reloaded - deactivating actors of types %v", storeName, hosted)
		}
		halt = append(halt, hosted...)
	}

	if len(changed) > 0 {
		warnUnusableStateStores(log, a.stateResolver, changed...)
	}
	if len(halt) == 0 {
		return
	}

	slices.Sort(halt)
	if err := a.placement.HaltActorTypes(ctx, halt, func(ctx context.Context) error {
		return a.table.HaltActorTypes(ctx, halt...)
	}); err != nil {
		log.Errorf("Error deactivating actors of types %v after their bound state store changed: %s", halt, err)
	}
}

// currentBoundStores returns the current revision of each bound state store,
// and whether it is loaded.
func (a *actors) currentBoundStores() map[string]boundStore {
	stores := make(map[string]boundStore)
	for _, bound := range a.stateResolver.BoundStores() {
		_, loaded := a.compStore.GetStateStore(bound.Name)
		stores[bound.Name] = boundStore{
			rev:    a.compStore.GetStateStoreRevision(bound.Name),
			loaded: loaded,
		}
	}
	return stores
}

func (a *actors) StateStoreResolver() actorstate.StoreResolver {
	return a.stateResolver
}

func (a *actors) RuntimeStatus() *runtimev1pb.ActorRuntime {
	const placementDisconnected = "placement: disconnected"

	select {
	case <-a.registerDoneCh:
		if a.disabled.Load() != nil {
			return &runtimev1pb.ActorRuntime{
				RuntimeStatus: runtimev1pb.ActorRuntime_DISABLED,
				Placement:     placementDisconnected,
			}
		}
	default:
		if a.disabled.Load() != nil {
			return &runtimev1pb.ActorRuntime{
				Placement:     placementDisconnected,
				RuntimeStatus: runtimev1pb.ActorRuntime_DISABLED,
			}
		}

		return &runtimev1pb.ActorRuntime{
			RuntimeStatus: runtimev1pb.ActorRuntime_INITIALIZING,
			StateStores:   a.boundStateStoresStatus(),
		}
	}

	hostReady := true
	statusMessage := "placement: connected"
	if !a.placement.Ready() {
		statusMessage = placementDisconnected
		hostReady = false
	}

	select {
	case <-a.readyCh:
	default:
		hostReady = false
	}

	tlen := a.table.Len()
	count := make([]*runtimev1pb.ActiveActorsCount, 0, len(tlen))
	for atype, alen := range tlen {
		count = append(count, &runtimev1pb.ActiveActorsCount{
			Type:  atype,
			Count: int32(alen), //nolint:gosec
		})
	}

	return &runtimev1pb.ActorRuntime{
		RuntimeStatus: runtimev1pb.ActorRuntime_RUNNING,
		ActiveActors:  count,
		Placement:     statusMessage,
		HostReady:     hostReady,
		StateStores:   a.boundStateStoresStatus(),
	}
}

// boundStateStoresStatus returns the state stores bound to actor types,
// sorted by name, each with its actor types, sorted, and whether the store
// can hold their state now. If it cannot, the error says why.
func (a *actors) boundStateStoresStatus() []*runtimev1pb.ActorRuntimeStateStore {
	bound := a.stateResolver.BoundStores()
	stores := make([]*runtimev1pb.ActorRuntimeStateStore, 0, len(bound))
	for _, b := range bound {
		store := &runtimev1pb.ActorRuntimeStateStore{
			Name:       b.Name,
			ActorTypes: b.ActorTypes,
			Usable:     true,
		}
		if err := a.stateResolver.CheckBoundStore(b.Name); err != nil {
			store.Usable = false
			store.Error = ptr.Of(err.Error())
		}
		stores = append(stores, store)
	}
	return stores
}

// ValidateHostEnvironment validates that actors can be initialized properly given a set of parameters
// And the mode the runtime is operating in.
func ValidateHostEnvironment(mTLSEnabled bool, mode modes.DaprMode, namespace string) error {
	switch mode {
	case modes.KubernetesMode:
		if mTLSEnabled && namespace == "" {
			return messages.ErrActorNamespaceRequired
		}
	}
	return nil
}
