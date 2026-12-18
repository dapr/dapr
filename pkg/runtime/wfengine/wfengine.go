/*
Copyright 2023 The Dapr Authors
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

package wfengine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	"github.com/dapr/dapr/pkg/actors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator"
	mcpserverapi "github.com/dapr/dapr/pkg/apis/mcpserver/v1alpha1"
	"github.com/dapr/dapr/pkg/config"
	runtimev1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	"github.com/dapr/dapr/pkg/runtime/processor"
	backendactors "github.com/dapr/dapr/pkg/runtime/wfengine/backends/actors"
	"github.com/dapr/dapr/pkg/runtime/wfengine/inprocess"
	schedule "github.com/dapr/dapr/pkg/runtime/wfengine/inprocess/schedule/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/wfregistrar"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/historysigning"
	"github.com/dapr/kit/crypto/spiffe/signer"
	"github.com/dapr/kit/logger"
)

var (
	log             = logger.NewLogger("dapr.runtime.wfengine")
	wfBackendLogger = logger.NewLogger("dapr.wfengine.durabletask.backend")
)

// ReservedWorkflowNamePrefix is the prefix daprd uses for managed (in-process)
// workflow names. The gRPC executor routes names with this prefix to the
// in-process executor.
const ReservedWorkflowNamePrefix = "dapr.internal."

type Interface interface {
	// Registrar is the consumer-side surface used by the processor to register
	// internal workflows for managed resources (MCPServers, etc.).
	wfregistrar.Registrar

	Run(context.Context) error
	RegisterGrpcServer(*grpc.Server)
	Client() backend.TaskHubClient
	RuntimeMetadata() *runtimev1pb.MetadataWorkflows
	InProcessExecutor() *inprocess.Executor
	ActivityActorType() string
	WorkflowActorType() string
	// ActivityFreeSlots returns how many more activities this sidecar can take
	// before its activity cap, and a channel closed on the next change.
	ActivityFreeSlots() (free uint32, changed <-chan struct{})
}

type Options struct {
	AppID          string
	Namespace      string
	Actors         actors.Interface
	Spec           *config.WorkflowSpec
	BackendManager processor.WorkflowBackendManager
	Resiliency     resiliency.Provider
	EventSink      orchestrator.EventSink
	ComponentStore *compstore.ComponentStore
	// Security is optional. When set,
	// SPIFFE JWT SVID injection is enabled for MCPServer resources that configure auth.spiffe.
	Security          security.Handler
	InProcessExecutor *inprocess.Executor

	EnableClusteredDeployment       bool
	ActorStateTTL                   bool
	WorkflowsRemoteActivityReminder bool
	WorkflowsFastPath               bool
	WorkflowHistorySigning          bool

	// WorkflowsStagedOperations is the WorkflowsStagedOperations preview feature:
	// see fallback.go.
	WorkflowsStagedOperations bool

	// GracefulShutdownDuration is daprd's --dapr-graceful-shutdown-seconds.
	GracefulShutdownDuration time.Duration

	// MaxRequestBodySize is the gRPC server max message size in bytes. The
	// orchestrator uses it to detect and gracefully stall workflows whose
	// history payload would exceed the GetWorkItems stream limit.
	MaxRequestBodySize int

	// Signer provides cryptographic signing and verification. If nil, history
	// signing is disabled.
	Signer *signer.Signer

	// May be nil when the WorkflowAccessPolicy feature is disabled.
	WorkflowAccessPolicies *workflowacl.Holder
}

type engine struct {
	appID                string
	namespace            string
	actors               actors.Interface
	getWorkItemsCount    atomic.Int32
	mcpRegistrationCount atomic.Int32
	// actorRegLock makes the "increment+check+RegisterActors" and
	// "decrement+check+UnRegisterActors" sequences atomic, so concurrent
	// connects/disconnects and MCP register/unregister cannot double-register
	// or unregister while another path believes actors are still live.
	actorRegLock     sync.Mutex
	actorsRegistered bool
	// sweeping counts the sweeps started by startSweep which have not
	// settled. The caller which started one releases the types once it has;
	// until then runFallback and stopFallback leave them alone, so no halt
	// gets ahead of the cancels it would wait on. Guarded by actorRegLock.
	sweeping int

	// fallback is the WorkflowsStagedOperations preview; nil when it is off.
	// Its registration state is guarded by actorRegLock.
	fallback *fallback

	// closedDisconnectContexts counts DAPR_WORKFLOW_TEST_CLOSE_DISCONNECT_CONTEXT
	// injections.
	closedDisconnectContexts atomic.Int64

	worker        backend.TaskHubWorker
	backend       *backendactors.Actors
	client        backend.TaskHubClient
	inProcessExec *inprocess.Executor
	compStore     *compstore.ComponentStore

	// streamShutdownCh is closed during shutdown to tell all connected
	// GetWorkItems streams to terminate, so the gRPC API server's GracefulStop
	// can complete promptly instead of blocking on long-lived worker streams.
	streamShutdownCh chan any

	registerGrpcServerFn func(grpcServer grpc.ServiceRegistrar)
}

func New(opts Options) (Interface, error) {
	var retPolicy *config.WorkflowStateRetentionPolicy
	if opts.Spec != nil {
		retPolicy = opts.Spec.StateRetentionPolicy
	}

	// Disable history signing if the WorkflowHistorySigning feature flag is not
	// enabled.
	s := opts.Signer
	if !opts.WorkflowHistorySigning {
		s = nil
	} else if s == nil {
		// The feature flag is explicitly enabled but mTLS is not available. This
		// is a misconfiguration. Signing requires mTLS for the SPIFFE identity
		// used as the signing key.
		return nil, errors.New("WorkflowHistorySigning feature flag is enabled but mTLS is not configured; workflow history signing requires mTLS to be active")
	} else if _, err := historysigning.Sign(s, historysigning.SignOptions{RawEvents: [][]byte{nil}}); err != nil {
		// Fail at startup rather than on the first workflow, for example when
		// the workload key algorithm is not supported for history signing.
		// The probe signs one empty event and stores nothing.
		return nil, fmt.Errorf("WorkflowHistorySigning feature flag is enabled but the workload identity cannot sign workflow history: %w", err)
	}

	// Scheduler-enforced concurrency limits gate per job delivery, which
	// the fast path's local drives bypass: fall back to durable reminders
	// when limits are configured.
	fastPath := opts.WorkflowsFastPath
	if fastPath && opts.Spec.HasSchedulerConcurrencyLimits() {
		log.Info("WorkflowsFastPath is enabled but scheduler-enforced workflow concurrency limits are configured; disabling the fast path so the limits are enforced")
		fastPath = false
	}
	// Pull dispatch executes activities on whichever host the scheduler
	// selects, so the fast path's local drives and janitor re-dispatches (which
	// target the placement owner) would race the scheduler's delivery.
	if fastPath && opts.Spec.HasPullActivityDispatch() {
		log.Info("WorkflowsFastPath is enabled but pull activity dispatch is configured; disabling the fast path so activities are dispatched through the scheduler")
		fastPath = false
	}
	if v := opts.Spec.GetMaxConcurrentActivityInvocations(); v != nil && opts.Spec.HasPullActivityDispatch() {
		log.Infof("Pull activity dispatch is configured with %d activity slots per sidecar", *v)
	}

	// If no backend was initialized by the manager, create a backend backed by actors
	bopts := backendactors.Options{
		AppID:                  opts.AppID,
		Namespace:              opts.Namespace,
		Actors:                 opts.Actors,
		Resiliency:             opts.Resiliency,
		EventSink:              opts.EventSink,
		ComponentStore:         opts.ComponentStore,
		RetentionPolicy:        retPolicy,
		Signer:                 s,
		MaxRequestBodySize:     opts.MaxRequestBodySize,
		WorkflowAccessPolicies: opts.WorkflowAccessPolicies,

		EnableClusteredDeployment:       opts.EnableClusteredDeployment,
		ActorStateTTL:                   opts.ActorStateTTL,
		WorkflowsRemoteActivityReminder: opts.WorkflowsRemoteActivityReminder,
		WorkflowsFastPath:               fastPath,
		WorkflowsStagedOperations:       opts.WorkflowsStagedOperations,
		GracefulShutdownDuration:        opts.GracefulShutdownDuration,
		ActivityDispatchPull:            opts.Spec.ActivityDispatchPull,
		Priority:                        opts.Spec,
	}
	if v := opts.Spec.GetMaxConcurrentActivityInvocations(); v != nil {
		bopts.MaxConcurrentActivityInvocations = *v
	}
	abackend, err := backendactors.New(bopts)
	if err != nil {
		return nil, err
	}

	inProcessExec := opts.InProcessExecutor
	if inProcessExec == nil {
		return nil, errors.New("InProcessExecutor is required")
	}

	wfe := &engine{
		appID:            opts.AppID,
		namespace:        opts.Namespace,
		actors:           opts.Actors,
		backend:          abackend,
		inProcessExec:    inProcessExec,
		compStore:        opts.ComponentStore,
		streamShutdownCh: make(chan any),
	}
	if opts.WorkflowsStagedOperations {
		wfe.fallback = newFallback(abackend.WatchExecutorPresence)
	}

	// Keep the actor refcount balanced when Executor.Run tears holders down
	// during shutdown: each torn-down holder represents one outstanding
	// EnsureActorsRegistered Add(+1) that would otherwise be left dangling.
	inProcessExec.SetOnMCPTeardown(func(string) {
		wfe.actorRegLock.Lock()
		defer wfe.actorRegLock.Unlock()
		if wfe.mcpRegistrationCount.Add(-1) == 0 && wfe.getWorkItemsCount.Load() == 0 && wfe.actorsRegistered {
			// Cancel parked work-item completions BEFORE unregistering:
			// UnRegisterActors' HaltAll waits on the actor turn locks those
			// completions hold, and with no executor nothing can deliver them.
			wfe.syncExecutorAvailable()
			if wfe.fallback != nil {
				if err := wfe.releaseLocalExecutor(context.Background()); err != nil {
					log.Warnf("Failed to unregister workflow actors during shutdown: %s", err)
				}
				return
			}
			err := abackend.UnRegisterActors(context.Background())
			wfe.actorsRegistered = false
			if err != nil {
				log.Warnf("Failed to unregister workflow actors during shutdown: %s", err)
			}
		}
	})

	grpcExec, registerGrpcServerFn := backend.NewGrpcExecutor(abackend, log,
		backend.WithOnGetWorkItemsConnectionCallback(wfe.onWorkItemConnection),
		backend.WithOnGetWorkItemsDisconnectCallback(wfe.onWorkItemDisconnection),
		backend.WithStreamSendTimeout(time.Second*10),
		backend.WithStreamShutdownChannel(wfe.streamShutdownCh),
		backend.WithHealthPingInterval(common.EnvDurationOr("DAPR_WORKFLOW_HEALTH_PING_INTERVAL", 0)),
		backend.WithWorkflowScheduleHandler(schedule.NewHandler(abackend, opts.Namespace, opts.AppID)),
	)
	// Installed whatever this app's flag: the target app's flag decides
	// whether an operation is staged, and a cross-app one may be staged on
	// another app's fallback host.
	registerGrpcServerFn = registerDispatchTokens(registerFallbackAware(registerGrpcServerFn), abackend.ActivityDispatched)

	var topts []backend.NewTaskWorkerOptions
	if opts.Spec.GetMaxConcurrentWorkflowInvocations() != nil {
		topts = []backend.NewTaskWorkerOptions{
			backend.WithMaxParallelism(*opts.Spec.GetMaxConcurrentWorkflowInvocations()),
		}
	}

	oworker := backend.NewWorkflowWorker(backend.WorkflowWorkerOptions{
		Backend:             abackend,
		Executor:            grpcExec,
		InProcessExecutor:   inProcessExec.Backend(),
		InProcessNamePrefix: ReservedWorkflowNamePrefix,
		Logger:              wfBackendLogger,
		AppID:               opts.AppID,
	}, topts...)

	topts = nil
	if opts.Spec.GetMaxConcurrentActivityInvocations() != nil {
		topts = []backend.NewTaskWorkerOptions{
			backend.WithMaxParallelism(*opts.Spec.GetMaxConcurrentActivityInvocations()),
		}
	}

	aworker := backend.NewActivityTaskWorkerWithInProcess(
		abackend,
		grpcExec,
		inProcessExec.Backend(),
		ReservedWorkflowNamePrefix,
		wfBackendLogger,
		topts...,
	)
	worker := backend.NewTaskHubWorker(abackend, oworker, aworker, wfBackendLogger)

	wfe.worker = worker
	wfe.registerGrpcServerFn = registerGrpcServerFn
	wfe.client = backend.NewTaskHubClient(abackend)
	return wfe, nil
}

// EnsureActorsRegistered bumps the MCP registration count and registers workflow
// actor types with placement if they aren't already. Callers (managed-workflow
// registrars such as MCPServer) MUST pair this with UnregisterMCPServer so the
// count is balanced and actors are torn down when no longer referenced.
func (wfe *engine) EnsureActorsRegistered(ctx context.Context) error {
	wfe.actorRegLock.Lock()
	defer wfe.actorRegLock.Unlock()

	wfe.mcpRegistrationCount.Add(1)
	if wfe.fallback != nil {
		// registerLocalExecutor marks the executor available once registered.
		if err := wfe.registerLocalExecutor(ctx); err != nil {
			wfe.mcpRegistrationCount.Add(-1)
			wfe.syncExecutorAvailable()
			return err
		}
		return nil
	}
	wfe.syncExecutorAvailable()
	if !wfe.actorsRegistered {
		log.Debug("Registering workflow actors for internal workflows")
		if err := wfe.backend.RegisterActors(ctx); err != nil {
			wfe.mcpRegistrationCount.Add(-1)
			wfe.syncExecutorAvailable()
			return err
		}
		wfe.actorsRegistered = true
	}
	return nil
}

func (wfe *engine) onWorkItemConnection(ctx context.Context) error {
	wfe.actorRegLock.Lock()
	defer wfe.actorRegLock.Unlock()

	wfe.getWorkItemsCount.Add(1)
	if wfe.fallback != nil {
		// No compensating decrement on error either; see below.
		// registerLocalExecutor marks the executor available once registered.
		return wfe.registerLocalExecutor(ctx)
	}
	wfe.syncExecutorAvailable()
	if !wfe.actorsRegistered {
		log.Debug("Registering workflow actors")
		if err := wfe.backend.RegisterActors(ctx); err != nil {
			// No compensating decrement: the executor invokes the paired
			// disconnect callback also when this callback errors, and a
			// second decrement would drift the count negative for good.
			return err
		}
		wfe.actorsRegistered = true
	}

	return nil
}

func (wfe *engine) onWorkItemDisconnection(ctx context.Context) error {
	if wfe.closeDisconnectContextForTest() {
		log.Warn("TEST INJECTION: closing the work-item stream context during the disconnect callback")
		done := make(chan struct{})
		close(done)
		ctx = closingContext{Context: context.WithoutCancel(ctx), done: done}
	}

	// The stream's transport can cancel ctx at any point during this call.
	// A cancelled ctx fails UnRegisterActors before any type is removed,
	// while actorsRegistered is still reset below: the host would keep
	// advertising the workflow actor types with no worker to run them.
	ctx = context.WithoutCancel(ctx)

	wfe.actorRegLock.Lock()
	wfe.getWorkItemsCount.Add(-1)
	settled := wfe.startSweep()
	wfe.actorRegLock.Unlock()
	if settled == nil {
		return nil
	}

	// The sweep is waited for without actorRegLock: it cancels the waiters
	// on other daprds with calls to the executor actor, which take seconds
	// while no daprd hosts its type, and a worker reconnecting meanwhile
	// would wait on the lock for all of them.
	settled()
	if hold := testSweepHold(); hold > 0 {
		time.Sleep(hold)
	}

	wfe.actorRegLock.Lock()
	defer wfe.actorRegLock.Unlock()
	wfe.sweeping--

	if wfe.localExecutor() {
		// An executor connected during the sweep, and keeps the types.
		return nil
	}

	if wfe.fallback != nil {
		return wfe.releaseLocalExecutor(ctx)
	}

	if wfe.actorsRegistered {
		log.Debug("Unregistering workflow actors")
		// Reset unconditionally. A HaltAll error comes after the types left
		// the table, so they are gone. A Table error means they are not:
		// with ctx made non-cancellable above and a ready runtime winning
		// in actors.waitForReady, that is only ErrActorRuntimeClosed at
		// shutdown.
		err := wfe.backend.UnRegisterActors(ctx)
		wfe.actorsRegistered = false
		if err != nil {
			return err
		}
	}

	return nil
}

// startSweep starts cancelling every parked work-item completion when this
// daprd has no executor left, by marking the executor unavailable, and
// returns the function that waits for those cancellations; nil otherwise.
// They are cancelled BEFORE the types are unregistered: UnRegisterActors'
// HaltAll waits on the actor turn locks those completions hold, and with no
// executor connected nothing can ever deliver them. A turn racing in after
// the sweep is cancelled at registration by the tracker. A connection during
// the sweep marks the executor available again, which ends its retries. The
// sweep counts in sweeping until the caller, which waits for it without the
// lock, takes the lock again and counts it out. Must be called with
// actorRegLock held.
func (wfe *engine) startSweep() (settled func()) {
	if wfe.localExecutor() {
		return nil
	}
	wfe.sweeping++
	return wfe.backend.StartSweep()
}

// testCloseDisconnectContext is a test-only fault injection: the first N
// work-item disconnect callbacks run with a stream context whose Done channel
// is already closed while Err still reports nil, the state the callback sees
// when the stream's transport closes just after the callback starts. Not a
// supported production knob.
var testCloseDisconnectContext = sync.OnceValue(func() int64 {
	return common.EnvInt64Or("DAPR_WORKFLOW_TEST_CLOSE_DISCONNECT_CONTEXT", 0)
})

// testSweepHold is a test-only fault injection: the disconnect of the last
// executor keeps actorRegLock released for this long after its sweep settled,
// as a sweep whose cancellations reach executor actors on other daprds can
// take seconds. Not a supported production knob.
var testSweepHold = sync.OnceValue(func() time.Duration {
	return common.EnvDurationOr("DAPR_WORKFLOW_TEST_SWEEP_HOLD", 0)
})

// closeDisconnectContextForTest reports whether this disconnect callback runs
// with a closing context under DAPR_WORKFLOW_TEST_CLOSE_DISCONNECT_CONTEXT.
func (wfe *engine) closeDisconnectContextForTest() bool {
	budget := testCloseDisconnectContext()
	return budget != 0 && wfe.closedDisconnectContexts.Add(1) <= budget
}

// closingContext is a context whose transport is closing: Done is closed,
// but Err does not report it yet. It keeps the values of the context it
// wraps, but not its cancellation.
type closingContext struct {
	context.Context
	done chan struct{}
}

func (c closingContext) Done() <-chan struct{} { return c.done }

// syncExecutorAvailable pushes current executor connectivity to the backend's
// pending-tasks tracker. Must be called with actorRegLock held. Flipping to
// unavailable cancels every parked work-item completion (see pendingTracker
// in the actors backend).
func (wfe *engine) syncExecutorAvailable() {
	wfe.backend.SetExecutorAvailable(wfe.getWorkItemsCount.Load() > 0 || wfe.mcpRegistrationCount.Load() > 0)
}

// RegisterMCPServer installs workflows and ensures actors are registered.
// Refcount bumps only on success. If actor registration fails after the
// inprocess workflows were installed, the inprocess registration is torn back
// down so a subsequent UnregisterMCPServer does not double-count: refcount and
// holder presence must agree.
func (wfe *engine) RegisterMCPServer(ctx context.Context, server mcpserverapi.MCPServer, store *compstore.ComponentStore, sec security.Handler) error {
	if err := wfe.inProcessExec.RegisterMCPServer(ctx, server, store, sec); err != nil {
		return err
	}
	if err := wfe.EnsureActorsRegistered(ctx); err != nil {
		wfe.inProcessExec.UnregisterMCPServer(server.Name)
		return err
	}
	return nil
}

// UnregisterMCPServer forwards to the in-process executor and decrements the
// MCP registration count. Unregisters workflow actors when the count drops to
// zero AND no external SDK workers are connected.
// Implements processor.internalWorkflowRegistrar.
func (wfe *engine) UnregisterMCPServer(serverName string) {
	if !wfe.inProcessExec.UnregisterMCPServer(serverName) {
		return
	}

	wfe.actorRegLock.Lock()
	wfe.mcpRegistrationCount.Add(-1)
	var settled func()
	if wfe.actorsRegistered {
		settled = wfe.startSweep()
	}
	wfe.actorRegLock.Unlock()
	if settled == nil {
		return
	}

	// Sweep parked completions before HaltAll, waiting for them without
	// actorRegLock; see the disconnect callback.
	settled()

	wfe.actorRegLock.Lock()
	defer wfe.actorRegLock.Unlock()
	wfe.sweeping--

	if wfe.localExecutor() || !wfe.actorsRegistered {
		// An executor connected during the sweep and keeps the types, or
		// another release already gave them up.
		return
	}
	if wfe.fallback != nil {
		if err := wfe.releaseLocalExecutor(context.Background()); err != nil {
			log.Warnf("Failed to unregister workflow actors: %s", err)
		}
		return
	}
	log.Debug("Unregistering workflow actors")
	err := wfe.backend.UnRegisterActors(context.Background())
	wfe.actorsRegistered = false
	if err != nil {
		log.Warnf("Failed to unregister workflow actors: %s", err)
	}
}

func (wfe *engine) InProcessExecutor() *inprocess.Executor {
	return wfe.inProcessExec
}

func (wfe *engine) RegisterGrpcServer(server *grpc.Server) {
	wfe.registerGrpcServerFn(server)
}

func (wfe *engine) Run(ctx context.Context) error {
	_, err := wfe.actors.Router(ctx)
	if err != nil {
		<-ctx.Done()
		return ctx.Err()
	}

	// Start the Durable Task worker, which will allow workflows to be scheduled and execute.
	if err := wfe.worker.Start(ctx); err != nil {
		return fmt.Errorf("failed to start workflow engine: %w", err)
	}

	if wfe.fallback != nil {
		go wfe.runFallback(ctx)
	}

	log.Info("Workflow engine started")
	<-ctx.Done()

	if wfe.fallback != nil {
		wfe.stopFallback()
		// After the worker shut down: the factories stay registered until
		// the actor runtime halts them.
		defer wfe.fallback.factoryCancel()
	}

	// Signal all connected GetWorkItems streams to terminate before draining the
	// worker, so the gRPC API server's GracefulStop does not block on them during
	// shutdown or a SIGHUP reload.
	close(wfe.streamShutdownCh)

	if err := wfe.worker.Shutdown(context.Background()); err != nil {
		return fmt.Errorf("failed to shutdown the workflow worker: %w", err)
	}

	log.Info("Workflow engine stopped")

	return nil
}

func (wfe *engine) Client() backend.TaskHubClient {
	return wfe.client
}

func (wfe *engine) ActivityActorType() string {
	return wfe.backend.ActivityActorType()
}

func (wfe *engine) WorkflowActorType() string {
	return wfe.backend.WorkflowActorType()
}

func (wfe *engine) ActivityFreeSlots() (uint32, <-chan struct{}) {
	return wfe.backend.ActivityFreeSlots()
}

func (wfe *engine) RuntimeMetadata() *runtimev1pb.MetadataWorkflows {
	return &runtimev1pb.MetadataWorkflows{
		ConnectedWorkers: wfe.getWorkItemsCount.Load(),
	}
}
