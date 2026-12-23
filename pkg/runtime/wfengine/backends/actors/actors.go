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

package actors

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cenkalti/backoff/v4"
	"github.com/google/uuid"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	"github.com/dapr/dapr/pkg/actors"
	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	actorerrors "github.com/dapr/dapr/pkg/actors/errors"
	"github.com/dapr/dapr/pkg/actors/reminders"
	"github.com/dapr/dapr/pkg/actors/table"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/activity"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/detached"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/pendingstart"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/ordering"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/retentioner"
	"github.com/dapr/dapr/pkg/config"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	"github.com/dapr/dapr/pkg/messages"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	"github.com/dapr/dapr/pkg/runtime/wfengine/backends/actors/pendingtracker"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	schedule "github.com/dapr/dapr/pkg/runtime/wfengine/inprocess/schedule/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/state"
	staterrors "github.com/dapr/dapr/pkg/runtime/wfengine/state/errors"
	"github.com/dapr/dapr/pkg/runtime/wfengine/state/list"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/local"
	"github.com/dapr/durabletask-go/backend/runtimestate"
	"github.com/dapr/kit/concurrency"
	"github.com/dapr/kit/crypto/spiffe/signer"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.wfengine.backend.actors")

const (
	WorkflowNameLabelKey    = "workflow"
	ActivityNameLabelKey    = "activity"
	ExecutorNameLabelKey    = "executor"
	RetentionerNameLabelKey = "retentioner"
	OrderingNameLabelKey    = "ordering"
)

type Options struct {
	AppID          string
	Namespace      string
	Actors         actors.Interface
	Resiliency     resiliency.Provider
	EventSink      orchestrator.EventSink
	ComponentStore *compstore.ComponentStore

	// experimental feature
	// enabling this will use the cluster tasks backend for pending tasks, instead of the default local implementation
	// the cluster tasks backend uses actors to share the state of pending tasks
	// allowing to deploy multiple daprd replicas and expose them through a loadbalancer
	EnableClusteredDeployment bool

	// Enables a feature to make activities send their results to workflow when
	// the workflow is running on a different application. Useful when using
	// cross app workflows. Ensures that activities are not retried forever if
	// the workflow app is not available, and instead queues the result for when
	// the workflow app is back online. Strongly recommended to always be enabled
	// if using the same Dapr version on all daprds.
	WorkflowsRemoteActivityReminder bool
	WorkflowsFastPath               bool

	// WorkflowsStagedOperations is the WorkflowsStagedOperations preview feature:
	// see fallback.go.
	WorkflowsStagedOperations bool

	// GracefulShutdownDuration is daprd's --dapr-graceful-shutdown-seconds.
	// It bounds how long an activity result publish in flight at shutdown
	// keeps its context.
	GracefulShutdownDuration time.Duration
	// ActivityDispatchPull resolves whether an activity name is
	// pull-dispatched (Configuration spec.workflow activityDispatchMode and
	// per-name overrides). Nil means never.
	ActivityDispatchPull func(activityName string) bool
	Priority             *config.WorkflowSpec

	// MaxConcurrentActivityInvocations is the per-sidecar activity cap, the
	// same value the engine's activity worker is limited to. 0 means no cap.
	// It bounds the free slots reported for pull dispatch.
	MaxConcurrentActivityInvocations int32

	RetentionPolicy *config.WorkflowStateRetentionPolicy
	Signer          *signer.Signer

	// MaxRequestBodySize is the gRPC server max message size in bytes. The
	// orchestrator uses it to detect and gracefully stall workflows whose
	// history payload would exceed the GetWorkItems stream limit.
	MaxRequestBodySize int

	// May be nil when the WorkflowAccessPolicy feature is disabled.
	WorkflowAccessPolicies *workflowacl.Holder
}

type Actors struct {
	appID                string
	namespace            string
	workflowActorType    string
	activityActorType    string
	retentionerActorType string
	executorActorType    string
	orderingActorType    string

	pendingTasksBackend    *pendingtracker.Tracker
	activityExecs          *activityExecutions
	resiliency             resiliency.Provider
	actors                 actors.Interface
	eventSink              orchestrator.EventSink
	compStore              *compstore.ComponentStore
	retentionPolicy        *config.WorkflowStateRetentionPolicy
	signer                 *signer.Signer
	maxRequestBodySize     int
	workflowAccessPolicies *workflowacl.Holder

	enableClusteredDeployment       bool
	workflowsRemoteActivityReminder bool
	workflowsFastPath               bool
	fallbackHosts                   bool
	gracefulShutdownDuration        time.Duration
	activityDispatchPull            func(activityName string) bool
	priority                        *config.WorkflowSpec
	pendingCompletions              *pending.Pending

	// durables hands a completion call the Durable of the work item its
	// result ended in; see completeDurably.
	durables *todo.Durables

	// orphans finds the results of this daprd's activity dispatches that a
	// forward cannot bring to their waiter; nil without
	// WorkflowsClusteredDeployment. See orphans.go.
	orphans *orphans
	reports *report.Store
	// rowPurges deletes the report rows of purged instances when rows
	// cannot expire; nil otherwise.
	rowPurges *rowPurges

	// activityCommitted counts activity work items handed to the engine and
	// not yet completed or abandoned, against activityCap. See credits.go.
	activityCap       int64
	activityCommitted atomic.Int64
	activityFree      notifier

	turns                *turnQueue
	activityWorkItemChan chan *backend.ActivityWorkItem

	// lastEventNano is the highest external-event ingestion timestamp (unix
	// nanoseconds) this backend has issued. It is used to hand out strictly
	// monotonic, process-unique timestamps to external events so that the
	// inbox dedup (dedup.IsDuplicateExternalEvent, keyed on event name and
	// timestamp) can tell two distinct concurrent RaiseEvent calls apart.
	lastEventNano atomic.Int64

	// droppedCompletions counts the completion deliveries swallowed by the
	// test-only DAPR_WORKFLOW_TEST_DROP_ACTIVITY_COMPLETIONS injection.
	droppedCompletions atomic.Int64

	// duplicatedTurnCompletions counts the workflow-turn completions
	// re-delivered by the test-only
	// DAPR_WORKFLOW_TEST_DUPLICATE_TURN_COMPLETIONS injection.
	duplicatedTurnCompletions atomic.Int64

	// pendingStartRedrives holds, per instance ID, the UnixNano of the last
	// re-drive poke; detached runs the pokes and the actor factories' detached
	// work between Start and Stop.
	pendingStartRedrives sync.Map
	detachedLock         sync.Mutex
	detached             *detached.Runner

	// regCancel ends the context the actor factories of the current
	// registration were built with. UnRegisterActors calls it once the types
	// are unregistered, and Stop calls it so that their background work never
	// outlives the backend.
	regLock   sync.Mutex
	regCancel context.CancelFunc

	stopped atomic.Bool

	// hostedCancel and executorCancel end the background work of the
	// workflow and executor factories registered last under
	// WorkflowsStagedOperations; see replaceCancel and retireTogether.
	// Guarded by the engine's actor registration lock.
	hostedCancel   context.CancelFunc
	executorCancel context.CancelFunc
	// hostedWakes cancels the local wakes of the workflow factory registered
	// last; see SetLocalExecutor. Guarded by the same lock.
	hostedWakes interface{ CancelWakes() }
}

var _ backend.Backend = (*Actors)(nil)

const pendingStartRedriveTimeout = 30 * time.Second

func (abe *Actors) detachedRunner() *detached.Runner {
	abe.detachedLock.Lock()
	defer abe.detachedLock.Unlock()
	return abe.detached
}

// redriveOverduePendingStart pokes the instance's workflow actor with a
// one-shot status fetch, whose handler re-asserts an overdue pending start's
// reminder. It runs detached and at most once per grace per instance, so the
// caller's store read never waits on the actor lock.
func (abe *Actors) redriveOverduePendingStart(id api.InstanceID) {
	runner := abe.detachedRunner()
	if runner == nil {
		return
	}
	now := time.Now().UnixNano()
	if last, ok := abe.pendingStartRedrives.Load(id); ok && now-last.(int64) < int64(pendingstart.RedriveGrace()) {
		return
	}
	abe.pendingStartRedrives.Store(id, now)
	runner.GoKeyed("redrive||"+string(id), func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, pendingStartRedriveTimeout)
		defer cancel()
		meta, err := abe.getWorkflowMetadataRemote(ctx, id, abe.appID)
		if err != nil {
			if !errors.Is(err, api.ErrInstanceNotFound) {
				log.Debugf("Failed to poke workflow actor '%s' to re-drive its overdue pending start: %v", id, err)
			}
			abe.pendingStartRedrives.Delete(id)
			return
		}
		if meta.GetRuntimeStatus() != protos.OrchestrationStatus_ORCHESTRATION_STATUS_PENDING {
			abe.pendingStartRedrives.Delete(id)
		}
	})
}

func New(opts Options) (*Actors, error) {
	actorTypes := NewActorTypes(opts.Namespace, opts.AppID)

	var pendingTasksBackend PendingTasksBackend
	var pendingCompletions *pending.Pending
	var orphanWaiters *orphans
	var reports *report.Store
	activityExecs := newActivityExecutions()
	durables := todo.NewDurables()
	if opts.EnableClusteredDeployment {
		pendingCompletions = pending.New()
		reports = report.New(opts.Actors, actorTypes.Activity)
		var onNonLocal func(string, any)
		var holdNonLocal func(context.Context, any)
		var dispatchOf func(string) any
		if !testLegacyActivityWaiters() {
			orphanWaiters = newOrphans(opts.Actors, actorTypes.Executor, pendingCompletions, reports)
			onNonLocal = orphanWaiters.markOrphaned
			holdNonLocal = orphanWaiters.hold
			dispatchOf = orphanWaiters.dispatchOf
		}
		var err error
		pendingTasksBackend, err = NewClusterTasksBackend(ClusterTasksBackendOptions{
			Actors:               opts.Actors,
			ExecutorActorType:    actorTypes.Executor,
			Pending:              pendingCompletions,
			Durables:             durables,
			OnNonLocalActivity:   onNonLocal,
			HoldNonLocalActivity: holdNonLocal,
			CheckDelivery:        activityExecs.checkDelivery,
			DispatchOf:           dispatchOf,
		})
		if err != nil {
			return nil, err
		}
	} else {
		pendingTasksBackend = local.NewTasksBackend()
	}

	// Wrapped so pending completions can be cancelled while no executor is
	// connected; see the pendingtracker package.
	trackedPendingTasksBackend := pendingtracker.New(pendingTasksBackend)
	if opts.WorkflowsStagedOperations {
		// The engine reports every executor count change under the
		// feature, and a fallback host registers with none.
		trackedPendingTasksBackend.SetExecutorAvailable(false)
	}

	return &Actors{
		appID:                  opts.AppID,
		namespace:              opts.Namespace,
		workflowActorType:      actorTypes.Workflow,
		activityActorType:      actorTypes.Activity,
		executorActorType:      actorTypes.Executor,
		retentionerActorType:   actorTypes.Retentioner,
		orderingActorType:      actorTypes.Ordering,
		actors:                 opts.Actors,
		resiliency:             opts.Resiliency,
		pendingTasksBackend:    trackedPendingTasksBackend,
		activityExecs:          activityExecs,
		durables:               durables,
		orphans:                orphanWaiters,
		reports:                reports,
		rowPurges:              newRowPurges(reports, instanceExists(opts.Actors, actorTypes.Workflow)),
		compStore:              opts.ComponentStore,
		turns:                  newTurnQueue(),
		activityWorkItemChan:   make(chan *backend.ActivityWorkItem, 1),
		eventSink:              opts.EventSink,
		retentionPolicy:        opts.RetentionPolicy,
		signer:                 opts.Signer,
		maxRequestBodySize:     opts.MaxRequestBodySize,
		workflowAccessPolicies: opts.WorkflowAccessPolicies,

		enableClusteredDeployment:       opts.EnableClusteredDeployment,
		workflowsRemoteActivityReminder: opts.WorkflowsRemoteActivityReminder,
		workflowsFastPath:               opts.WorkflowsFastPath,
		fallbackHosts:                   opts.WorkflowsStagedOperations,
		gracefulShutdownDuration:        opts.GracefulShutdownDuration,
		activityDispatchPull:            opts.ActivityDispatchPull,
		priority:                        opts.Priority,
		pendingCompletions:              pendingCompletions,
		activityCap:                     int64(opts.MaxConcurrentActivityInvocations),
	}, nil
}

func (abe *Actors) RegisterActors(ctx context.Context) error {
	atable, err := abe.actors.Table(ctx)
	if err != nil {
		return err
	}

	// The factories' background work lives as long as this registration, not
	// as long as the worker stream or call that triggered it: the types stay
	// registered while any other worker is connected. It takes no values from
	// ctx, which can be that stream's. The runtime is ready once Table has
	// returned, so the factories do not wait on the uncancelled context.
	regCtx, regCancel := context.WithCancel(context.Background())
	factories, err := workflow.Factories(regCtx, abe.factoryOptions())
	if err != nil {
		regCancel()
		return err
	}

	if abe.enableClusteredDeployment {
		ef, eerr := abe.executorFactory(regCtx)
		if eerr != nil {
			regCancel()
			return eerr
		}
		factories = append(factories, ef)
	}
	abe.swapRegCancel(regCancel)

	atable.RegisterActorTypes(table.RegisterActorTypeOptions{
		Factories: factories,
	})

	return nil
}

// factoryOptions returns the options of the workflow actor factories. The
// executor actor's factory is built apart, by executorFactory.
func (abe *Actors) factoryOptions() workflow.Options {
	actorTypeBuilder := common.NewActorTypeBuilder(abe.namespace)
	oopts := orchestrator.Options{
		AppID:                  abe.appID,
		Namespace:              abe.namespace,
		WorkflowActorType:      abe.workflowActorType,
		ActivityActorType:      abe.activityActorType,
		Resiliency:             abe.resiliency,
		Actors:                 abe.actors,
		RetentionActorType:     abe.retentionerActorType,
		RetentionPolicy:        abe.retentionPolicy,
		Signer:                 abe.signer,
		MaxRequestBodySize:     abe.maxRequestBodySize,
		WorkflowAccessPolicies: abe.workflowAccessPolicies,
		FastPath:               abe.workflowsFastPath,
		Fallback:               abe.fallbackFunc(),
		Detached:               abe.detachedRunner(),
		Priority:               abe.priority,
		PurgeReportRows:        abe.rowPurges.purgeFunc(),
		Scheduler: func(ctx context.Context, wi *backend.WorkflowWorkItem) error {
			log.Debugf("%s: scheduling workflow execution with durabletask engine", wi.InstanceID)

			if err := abe.requireLocalExecutor(); err != nil {
				return err
			}

			// Waits, in priority order, until the engine has a workflow slot.
			return abe.turns.wait(ctx, wi)
		},
		EventSink:        abe.eventSink,
		ActorTypeBuilder: actorTypeBuilder,
	}

	aopts := activity.Options{
		Detached:          abe.detachedRunner(),
		AppID:             abe.appID,
		Namespace:         abe.namespace,
		ActivityActorType: abe.activityActorType,
		WorkflowActorType: abe.workflowActorType,
		Scheduler: func(ctx context.Context, wi *backend.ActivityWorkItem) error {
			log.Debugf(
				"%s: scheduling [%s#%d] activity execution with durabletask engine",
				wi.InstanceID,
				wi.NewEvent.GetTaskScheduled().GetName(),
				wi.NewEvent.GetEventId())

			pull, _ := wi.Properties[todo.PullProperty].(bool)
			if err := abe.requireLocalExecutor(); err != nil {
				if pull {
					// Nothing here can run it: the scheduler picks another
					// sidecar instead of failing the trigger.
					return actorerrors.ErrNoCapacity
				}
				return err
			}
			if !abe.reserveActivity(pull) {
				return actorerrors.ErrNoCapacity
			}

			if abe.orphans != nil {
				abe.orphans.track(wi)
			}
			select {
			case <-ctx.Done(): // engine is shutting down
				if abe.orphans != nil {
					abe.orphans.untrack(wi)
				}
				abe.releaseActivity()
				return ctx.Err()
			case abe.activityWorkItemChan <- wi: // blocks until the engine is ready to process the work item
				return nil
			}
		},
		Actors:                          abe.actors,
		ActorTypeBuilder:                actorTypeBuilder,
		WorkflowAccessPolicies:          abe.workflowAccessPolicies,
		Signer:                          abe.signer,
		WorkflowsRemoteActivityReminder: abe.workflowsRemoteActivityReminder,
		FastPath:                        abe.workflowsFastPath,
		Fallback:                        abe.fallbackFunc(),
		GracefulShutdownDuration:        abe.gracefulShutdownDuration,
		DispatchPull:                    abe.activityDispatchPull,
		ReceivedPriority:                abe.priority.ActivityReceivedPriority,
		ExecutionHeld:                   abe.ActivityExecutionHeld,
		RegisterResolver:                abe.RegisterActivityResolver,
	}

	return workflow.Options{
		Orchestrator: oopts,
		Activity:     aopts,
		Retentioner: retentioner.Options{
			Actors:            abe.actors,
			WorkflowActorType: abe.workflowActorType,
			ActorType:         abe.retentionerActorType,
		},
		Ordering: ordering.Options{
			Actors:            abe.actors,
			WorkflowActorType: abe.workflowActorType,
			ActorType:         abe.orderingActorType,
		},
		WorkflowActorType:  abe.workflowActorType,
		ActivityActorType:  abe.activityActorType,
		RetentionActorType: abe.retentionerActorType,
	}
}

func (abe *Actors) UnRegisterActors(ctx context.Context) error {
	table, err := abe.actors.Table(ctx)
	if err != nil {
		// The types are still registered: keep their background work, Stop
		// or the next registration ends it.
		return err
	}

	// Stop the factories' background work once the types are unregistered,
	// so it still serves the turns HaltAll waits on.
	defer abe.swapRegCancel(nil)

	actorTypes := []string{
		abe.workflowActorType,
		abe.activityActorType,
		abe.retentionerActorType,
		abe.orderingActorType,
	}
	// Under WorkflowsStagedOperations the executor actor type is registered
	// apart from the others; the table ignores it if it is not registered.
	if abe.enableClusteredDeployment || abe.fallbackHosts {
		actorTypes = append(actorTypes, abe.executorActorType)
	}

	return table.UnRegisterActorTypes(actorTypes...)
}

// swapRegCancel installs the cancel func of the current registration and
// ends the previous registration's context, if any. A registration that
// lands after Stop is ended at once: nothing else would cancel it. Stop sets
// stopped before it takes regLock, so checking it under the lock cannot miss
// it.
func (abe *Actors) swapRegCancel(cancel context.CancelFunc) {
	abe.regLock.Lock()
	prev := abe.regCancel
	abe.regCancel = cancel
	if cancel != nil && abe.stopped.Load() {
		abe.regCancel = nil
		defer cancel()
	}
	abe.regLock.Unlock()
	if prev != nil {
		prev()
	}
}

// requireActorStateStore gates the externally driven workflow operations
// which enter through the actor router. While no actor state store is
// configured the workflow actor types are not advertised to placement, so
// routing would retry indefinitely instead of surfacing an error; fail fast
// with the same error the state-reading paths return. The actor state store
// can be hot reloaded, so this is evaluated per call. When
// spec.workflow.stateStore binds this app's workflow actor types to another
// state store, an operation on this app's workflows requires that store too,
// so it fails with an error naming it before reaching the workflow actor. An
// operation on another app's workflow (targetAppID) uses that app's store,
// which its own sidecar resolves.
func (abe *Actors) requireActorStateStore(targetAppID string) error {
	if _, _, ok := abe.compStore.GetStateStoreActor(); !ok {
		return messages.ErrActorRuntimeNotFound
	}
	if targetAppID != "" && targetAppID != abe.appID {
		return nil
	}
	if _, _, err := abe.actors.StateStoreResolver().Resolve(abe.workflowActorType); err != nil {
		return err
	}
	return nil
}

// noWorkerError rewrites the actor routing failures a workflow operation hits
// while no workflow worker is connected for the target app. The workflow actor
// types are hosted only while a worker holds an open work item stream (or an
// MCP server is registered): placement then has no host for them, or a host
// still named by a stale placement table has already unregistered them.
func (abe *Actors) noWorkerError(err error, targetAppID string) error {
	if err == nil {
		return nil
	}
	actorType, terr := abe.targetWorkflowActorType(targetAppID)
	if terr != nil || (!isActorNotRegisteredError(err, actorType) && !isActorNoAddressError(err, actorType) && !isReminderNotHostedError(err)) {
		return err
	}
	if serr := abe.requireActorStateStore(targetAppID); serr != nil {
		return serr
	}
	if targetAppID == "" {
		targetAppID = abe.appID
	}
	return fmt.Errorf("%w for app '%s' (the app must be running with its workflow worker registered with its Dapr sidecar before workflows can be started, raised, terminated, purged or waited on; retry once it has connected): %w", wferrors.ErrNoWorkerConnected, targetAppID, err)
}

// isActorNotRegisteredError reports whether the host that placement routed to
// does not register actorType. The two predicates below match on the actor
// type, rather than the error type, because remote hosts return these errors
// as wire strings, and so an error a remote workflow actor propagated from
// another app (such as a child purge) is not attributed to the target.
func isActorNotRegisteredError(err error, actorType string) bool {
	return err != nil && strings.Contains(err.Error(), "actor type "+actorType+" not registered")
}

// isReminderNotHostedError reports whether a workflow actor that was still
// active failed to create a reminder because its host unregistered the
// workflow actor types mid call.
func isReminderNotHostedError(err error) bool {
	return err != nil && strings.Contains(err.Error(), reminders.ErrReminderOpActorNotHosted.Error())
}

// isActorNoAddressError reports whether placement has no host for actorType.
func isActorNoAddressError(err error, actorType string) bool {
	return err != nil && strings.Contains(err.Error(), "did not find address for actor '"+actorType+"/")
}

// targetWorkflowActorType resolves the workflow actor type for a router
// target, returning the local type when the target is empty or this app. The
// app ID is validated here rather than trusting the caller: requests entering
// through the durabletask gRPC service (rerun, and the client operations SDKs
// can call directly) do not pass through the Universal API validation, and the
// app ID is interpolated into the derived actor type name.
func (abe *Actors) targetWorkflowActorType(target string) (string, error) {
	if target == "" || target == abe.appID {
		return abe.workflowActorType, nil
	}

	if !common.ValidAppID(target) {
		return "", messages.ErrInvalidWorkflowAppID.WithFormat(target)
	}

	return common.NewActorTypeBuilder(abe.namespace).Workflow(target), nil
}

// RerunWorkflowFromEvent implements backend.Backend and reruns a workflow from
// a specific event ID.
func (abe *Actors) RerunWorkflowFromEvent(ctx context.Context, req *backend.RerunWorkflowFromEventRequest) (api.InstanceID, error) {
	if err := abe.requireActorStateStore(req.GetRouter().GetTargetAppID()); err != nil {
		return "", err
	}

	if len(req.GetSourceInstanceID()) == 0 {
		return "", status.Error(codes.InvalidArgument, "rerun workflow source instance ID is required")
	}

	if req.NewInstanceID == nil {
		u, err := uuid.NewRandom()
		if err != nil {
			return "", fmt.Errorf("failed to generate instance ID: %w", err)
		}

		req.NewInstanceID = new(u.String())
	}

	if req.GetSourceInstanceID() == req.GetNewInstanceID() {
		return "", status.Error(codes.InvalidArgument, "rerun workflow instance ID must be different from the original instance ID")
	}
	for _, id := range []string{req.GetSourceInstanceID(), req.GetNewInstanceID()} {
		if err := schedule.CheckCreate(ctx, "", id); err != nil {
			return "", err
		}
	}

	// A router targeting another app means the source instance (and therefore
	// the forked instance) lives on that app: fork on its workflow actor. The
	// subsequent RerunWorkflowInstance hop is a same-app self-call there.
	actorType, err := abe.targetWorkflowActorType(req.GetRouter().GetTargetAppID())
	if err != nil {
		return "", err
	}

	requestBytes, err := proto.Marshal(req)
	if err != nil {
		return "", fmt.Errorf("failed to marshal RerunWorkflowFromEvent: %w", err)
	}

	areq := internalsv1pb.NewInternalInvokeRequest(todo.ForkWorkflowHistory).
		WithActor(actorType, req.GetSourceInstanceID()).
		WithData(requestBytes).
		WithContentType(invokev1.ProtobufContentType)

	engine, err := abe.actors.Router(ctx)
	if err != nil {
		return "", err
	}

	res, err := engine.Call(ctx, areq)
	markFallback(ctx, res)
	if err != nil {
		return "", abe.noWorkerError(err, req.GetRouter().GetTargetAppID())
	}

	return api.InstanceID(req.GetNewInstanceID()), nil
}

// CreateWorkflowInstance implements backend.Backend and creates a new workflow instance.
//
// Internally, creating a workflow instance also creates a new actor with the same ID. The create
// request is saved into the actor's "inbox" and then executed via a reminder thread. If the app is
// scaled out across multiple replicas, the actor might get assigned to a replicas other than this one.
func (abe *Actors) CreateWorkflowInstance(ctx context.Context, req *backend.CreateWorkflowInstanceRequest) error {
	if err := abe.requireActorStateStore(req.GetStartEvent().GetRouter().GetTargetAppID()); err != nil {
		return err
	}

	e := req.GetStartEvent()

	var workflowInstanceID string

	if es := e.GetExecutionStarted(); es == nil {
		return errors.New("the history event must be an ExecutionStartedEvent")
	} else if oi := es.GetWorkflowInstance(); oi == nil {
		return errors.New("the ExecutionStartedEvent did not contain orchestration instance information")
	} else {
		workflowInstanceID = oi.GetInstanceId()
		if err := schedule.CheckCreate(ctx, es.GetName(), workflowInstanceID); err != nil {
			return err
		}
		// An explicit unspecified level is the same as no level.
		if p := es.GetPriority(); p.GetPriorityLevel() != protos.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED {
			if _, ok := config.PriorityLevelOf(p.GetPriorityLevel()); !ok {
				return status.Errorf(codes.InvalidArgument, "unknown priority level %d: must be one of %s", p.GetPriorityLevel(), strings.Join(config.PriorityLevels, ", "))
			}
		}
		if o := es.GetOrdering(); o != nil {
			if err := ordering.ValidateKey(o.GetKey()); err != nil {
				return err
			}
			if err := ordering.ValidatePolicy(o.GetOnPredecessorFailure()); err != nil {
				return err
			}
		}
	}

	// Stamp the local app as the source before marshalling, mirroring the
	// child-workflow path: the target uses SourceAppID for access policy
	// decisions and for routing completions back to the caller.
	if r := e.GetRouter(); r != nil && r.GetSourceAppID() == "" {
		r.SourceAppID = abe.appID
	}

	// A router targeting another app schedules the workflow on that app's
	// workflow actor rather than the local one.
	actorType, err := abe.targetWorkflowActorType(e.GetRouter().GetTargetAppID())
	if err != nil {
		return err
	}

	// Forward the whole request so the instance ID reuse policy survives the
	// hop to the workflow actor.
	requestBytes, err := proto.Marshal(req)
	if err != nil {
		return fmt.Errorf("failed to marshal CreateWorkflowInstanceRequest: %w", err)
	}

	// Invoke the well-known workflow actor directly, which will be created by
	// this invocation request. Note that this request goes directly to the actor
	// runtime.
	ireq := internalsv1pb.NewInternalInvokeRequest(todo.CreateWorkflowInstanceMethod).
		WithActor(actorType, workflowInstanceID).
		WithData(requestBytes).
		WithContentType(invokev1.ProtobufContentType)
	start := time.Now()

	router, err := abe.actors.Router(ctx)
	if err != nil {
		return err
	}

	err = backoff.Retry(func() error {
		res, eerr := router.Call(ctx, ireq)
		markFallback(ctx, res)

		// A host named by a stale placement table no longer registers the
		// type: placement is about to drop it, so retry.
		if errors.Is(eerr, actorerrors.ErrCreatingActor) || isActorNotRegisteredError(eerr, actorType) {
			return eerr
		}

		// No host serves the workflow actor type, so no worker is connected
		// for the app. The router already spent its not-found retry budget.
		if isActorNoAddressError(eerr, actorType) {
			return backoff.Permanent(eerr)
		}

		// Aborted: a completed child refuses reuse of its ID until its
		// parent acknowledges the completion.
		status, ok := status.FromError(eerr)
		if ok && (status.Code() == codes.FailedPrecondition ||
			status.Code() == codes.Unavailable ||
			status.Code() == codes.Aborted) {
			return eerr
		}

		return backoff.Permanent(eerr)
	}, backoff.WithContext(common.NewJitterBackoff(common.RetryBackoffBase, common.RetryBackoffCap), ctx))

	elapsed := diag.ElapsedSince(start)
	if err != nil {
		// failed request to CREATE workflow, record count and latency metrics.
		diag.DefaultWorkflowMonitoring.WorkflowOperationEvent(ctx, diag.CreateWorkflow, diag.StatusFailed, elapsed)
		return abe.noWorkerError(err, e.GetRouter().GetTargetAppID())
	}
	// successful request to CREATE workflow, record count and latency metrics.
	diag.DefaultWorkflowMonitoring.WorkflowOperationEvent(ctx, diag.CreateWorkflow, diag.StatusSuccess, elapsed)

	return nil
}

// GetWorkflowMetadata implements backend.Backend
func (abe *Actors) GetWorkflowMetadata(ctx context.Context, id api.InstanceID, router *protos.TaskRouter) (*backend.WorkflowMetadata, error) {
	if target := router.GetTargetAppID(); target != "" && target != abe.appID {
		return abe.getWorkflowMetadataRemote(ctx, id, target)
	}

	wstate, err := abe.loadInternalState(ctx, id)
	if err != nil {
		return nil, err
	}

	if wstate == nil {
		return nil, api.ErrInstanceNotFound
	}

	// This store read is the only thing a status-guarding client does to an
	// instance whose start reminder was lost.
	if pendingstart.Overdue(wstate, time.Now()) != nil {
		abe.redriveOverduePendingStart(id)
	}

	rstate := runtimestate.NewWorkflowRuntimeState(string(id), wstate.CustomStatus, wstate.History)

	name, _ := runtimestate.Name(rstate)
	createdAt, _ := runtimestate.CreatedTime(rstate)
	lastUpdated, _ := runtimestate.LastUpdatedTime(rstate)
	input, _ := runtimestate.Input(rstate)
	output, _ := runtimestate.Output(rstate)
	failureDetuils, _ := runtimestate.FailureDetails(rstate)

	var startedAt *timestamppb.Timestamp
	if t := runtimestate.GetStartedTime(rstate); !t.IsZero() {
		startedAt = timestamppb.New(t)
	}

	return &backend.WorkflowMetadata{
		InstanceId:     string(id),
		Name:           name,
		RuntimeStatus:  runtimestate.RuntimeStatus(rstate),
		CreatedAt:      timestamppb.New(createdAt),
		StartedAt:      startedAt,
		LastUpdatedAt:  timestamppb.New(lastUpdated),
		Input:          input,
		Output:         output,
		CustomStatus:   rstate.GetCustomStatus(),
		FailureDetails: failureDetuils,
		Version:        state.WorkflowVersion(rstate.GetOldEvents()),
	}, nil
}

// getWorkflowMetadataRemote fetches metadata for an instance owned by another
// app via a one-shot WaitForRuntimeStatus stream on its workflow actor. The
// MetadataFetchOnly flag makes the target reply immediately (or with
// not-found) instead of parking the stream; an older target daprd ignores the
// flag and this degrades to waiting for the next status change.
func (abe *Actors) getWorkflowMetadataRemote(ctx context.Context, id api.InstanceID, targetAppID string) (*backend.WorkflowMetadata, error) {
	actorType, err := abe.targetWorkflowActorType(targetAppID)
	if err != nil {
		return nil, err
	}

	actorRouter, err := abe.actors.Router(ctx)
	if err != nil {
		return nil, err
	}

	req := internalsv1pb.
		NewInternalInvokeRequest(todo.WaitForRuntimeStatus).
		WithActor(actorType, string(id)).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			todo.MetadataFetchOnly: {"true"},
		})

	var meta *backend.WorkflowMetadata
	err = actorRouter.CallStream(ctx, req, func(resp *internalsv1pb.InternalInvokeResponse) (bool, error) {
		// Nonexistence arrives as a not-found status rather than a stream
		// error, which the actor routers would retry as transient.
		if resp.GetStatus().GetCode() == http.StatusNotFound {
			return true, nil
		}
		data := resp.GetMessage().GetData()
		if data == nil {
			return false, fmt.Errorf("workflow metadata response from app '%s' has status %d and no payload", targetAppID, resp.GetStatus().GetCode())
		}
		var m backend.WorkflowMetadata
		if perr := data.UnmarshalTo(&m); perr != nil {
			return false, perr
		}
		meta = &m
		return true, nil
	})
	if err != nil {
		// Actor invocations carry errors as wire strings; normalise not-found
		// so callers can rely on errors.Is.
		if strings.HasSuffix(err.Error(), api.ErrInstanceNotFound.Error()) {
			return nil, api.ErrInstanceNotFound
		}
		return nil, abe.noWorkerError(err, targetAppID)
	}
	if meta == nil {
		return nil, api.ErrInstanceNotFound
	}
	return meta, nil
}

// AbandonActivityWorkItem implements backend.Backend. It gets called by durabletask-go when there is
// an unexpected failure in the workflow activity execution pipeline.
func (abe *Actors) AbandonActivityWorkItem(ctx context.Context, wi *backend.ActivityWorkItem) error {
	defer abe.releaseActivity()
	if abe.orphans != nil {
		abe.orphans.untrack(wi)
	}

	log.Warnf("%s: aborting activity execution (::%d)", wi.InstanceID, wi.NewEvent.GetEventId())

	// As for a workflow work item: a completion call waiting on this result
	// sees the execution settle unsaved.
	abe.fulfilActivityDurable(wi)

	// Sending false signals the waiting activity actor to abort the activity execution.
	if channel, ok := wi.Properties[todo.CallbackChannelProperty]; ok {
		channel.(chan bool) <- false
	}

	return nil
}

// AbandonWorkflowWorkItem implements backend.Backend. It gets called by durabletask-go when there is
// an unexpected failure in the workflow orchestration execution pipeline.
func (abe *Actors) AbandonWorkflowWorkItem(ctx context.Context, wi *backend.WorkflowWorkItem) error {
	log.Warnf("%s: aborting workflow execution", wi.InstanceID)

	// A result whose processing failed ends here rather than in
	// CompleteWorkflowWorkItem; the completion call then waits to see the
	// turn settle unsaved.
	abe.fulfilDurable(wi)

	// Sending false signals the waiting workflow actor to abort the workflow execution.
	// TODO: @joshvanl: remove
	if channel, ok := wi.Properties[todo.CallbackChannelProperty]; ok {
		channel.(chan bool) <- false
	}

	return nil
}

// AddNewWorkflowEvent implements backend.Backend and sends the event e to the workflow actor identified by id.
func (abe *Actors) AddNewWorkflowEvent(ctx context.Context, id api.InstanceID, e *backend.HistoryEvent) error {
	if err := abe.requireActorStateStore(e.GetRouter().GetTargetAppID()); err != nil {
		return err
	}

	// External events (RaiseEvent) are stamped with a wall-clock timestamp by
	// the caller and deduped downstream by (event name, timestamp). Two
	// RaiseEvent calls racing on the same wall-clock nanosecond would then be
	// indistinguishable and one would be wrongly dropped as a redelivery. Give
	// each external event a strictly monotonic, process-unique ingestion
	// timestamp here, at the single point where it enters the actor backend, so
	// distinct events never collide while a genuine redelivery (the same
	// already-marshalled bytes resent on actor-call retry) keeps its timestamp.
	if e.GetEventRaised() != nil {
		e.Timestamp = abe.uniqueEventTimestamp()
	}

	// If the event carries a router with a foreign target app ID (e.g. a
	// recursive ExecutionTerminated for a cross-app sub-orchestrator), the
	// event must reach the workflow actor in that other app rather than the
	// local one. Otherwise the local actor reports "no such instance" and
	// retries forever.
	actorType, err := abe.targetWorkflowActorType(e.GetRouter().GetTargetAppID())
	if err != nil {
		return err
	}

	data, err := proto.Marshal(e)
	if err != nil {
		return err
	}

	// Send the event to the corresponding workflow actor, which will store it in its event inbox.
	req := internalsv1pb.
		NewInternalInvokeRequest(todo.AddWorkflowEventMethod).
		WithActor(actorType, string(id)).
		WithData(data).
		WithContentType(invokev1.OctetStreamContentType)

	router, err := abe.actors.Router(ctx)
	if err != nil {
		return err
	}

	start := time.Now()
	res, err := router.Call(ctx, req)
	markFallback(ctx, res)

	elapsed := diag.ElapsedSince(start)
	if err != nil {
		// failed request to ADD EVENT, record count and latency metrics.
		diag.DefaultWorkflowMonitoring.WorkflowOperationEvent(ctx, diag.AddEvent, diag.StatusFailed, elapsed)
		return abe.noWorkerError(err, e.GetRouter().GetTargetAppID())
	}
	// successful request to ADD EVENT, record count and latency metrics.
	diag.DefaultWorkflowMonitoring.WorkflowOperationEvent(ctx, diag.AddEvent, diag.StatusSuccess, elapsed)

	return nil
}

// uniqueEventTimestamp returns a timestamp that is strictly greater than any
// previously returned by this backend, so that concurrently ingested external
// events are never assigned the same value. It clamps to wall-clock time when
// the clock has advanced and otherwise increments the last issued value by a
// nanosecond, keeping drift negligible under contention.
func (abe *Actors) uniqueEventTimestamp() *timestamppb.Timestamp {
	now := time.Now().UnixNano()
	for {
		prev := abe.lastEventNano.Load()
		next := now
		if next <= prev {
			next = prev + 1
		}
		if abe.lastEventNano.CompareAndSwap(prev, next) {
			return timestamppb.New(time.Unix(0, next))
		}
	}
}

// ActivityDispatched records the completion token of an activity work item as
// it goes to a worker of this daprd, which the engine mints and does not
// tell the backend otherwise. A refused report that carries another token
// is then not this dispatch's; see orphans.ownRefusal.
func (abe *Actors) ActivityDispatched(instanceID string, taskID int32, token string) {
	if abe.orphans != nil {
		abe.orphans.dispatchedToken(common.ActivityActorID(instanceID, taskID), token)
	}
}

// CompleteActivityWorkItem implements backend.Backend
func (abe *Actors) CompleteActivityWorkItem(ctx context.Context, wi *backend.ActivityWorkItem) error {
	defer abe.releaseActivity()
	abe.activityExecs.taken(common.ActivityActorID(string(wi.InstanceID), wi.NewEvent.GetEventId()))
	if abe.orphans != nil {
		abe.orphans.untrack(wi)
	}

	abe.fulfilActivityDurable(wi)
	// Sending true signals the waiting activity actor to complete the execution normally.
	wi.Properties[todo.CallbackChannelProperty].(chan bool) <- true
	return nil
}

// CompleteWorkflowWorkItem implements backend.Backend
func (abe *Actors) CompleteWorkflowWorkItem(ctx context.Context, wi *backend.WorkflowWorkItem) error {
	abe.fulfilDurable(wi)
	// Sending true signals the waiting workflow actor to complete the execution normally.
	wi.Properties[todo.CallbackChannelProperty].(chan bool) <- true
	return nil
}

// CreateTaskHub implements backend.Backend
func (*Actors) CreateTaskHub(context.Context) error {
	return nil
}

// DeleteTaskHub implements backend.Backend
func (*Actors) DeleteTaskHub(context.Context) error {
	return errors.New("not supported")
}

// GetWorkflowRuntimeState implements backend.Backend
func (abe *Actors) GetWorkflowRuntimeState(ctx context.Context, owi *backend.WorkflowWorkItem) (*backend.WorkflowRuntimeState, error) {
	state, err := abe.loadInternalState(ctx, owi.InstanceID)
	if err != nil {
		return nil, err
	}

	if state == nil {
		return nil, api.ErrInstanceNotFound
	}

	runtimeState := runtimestate.NewWorkflowRuntimeState(string(owi.InstanceID), state.CustomStatus, state.History)

	return runtimeState, nil
}

func (abe *Actors) WatchWorkflowRuntimeStatus(ctx context.Context, id api.InstanceID, taskRouter *protos.TaskRouter, condition func(*backend.WorkflowMetadata) bool) error {
	log.Debugf("Actor backend streaming WorkflowRuntimeStatus %s", id)

	// The operation this watch follows was served by a fallback host: the
	// instance does not change until it moves to a daprd with an executor.
	if ServedByFallback(ctx) {
		return nil
	}

	// A router targeting another app watches that app's workflow actor. This
	// backs cross-app WaitForWorkflowStart/Completion (e.g. a cross-app
	// schedule returns only once the instance has started on the target app).
	actorType, err := abe.targetWorkflowActorType(taskRouter.GetTargetAppID())
	if err != nil {
		return err
	}

	router, err := abe.actors.Router(ctx)
	if err != nil {
		return err
	}

	req := internalsv1pb.
		NewInternalInvokeRequest(todo.WaitForRuntimeStatus).
		WithActor(actorType, string(id)).
		WithContentType(invokev1.ProtobufContentType)

	wait := time.Millisecond * 500
	for {
		err = router.CallStream(ctx, req, func(resp *internalsv1pb.InternalInvokeResponse) (bool, error) {
			var meta backend.WorkflowMetadata
			perr := resp.GetMessage().GetData().UnmarshalTo(&meta)
			if perr != nil {
				log.Errorf("Failed to unmarshal orchestration metadata: %s", perr)
				return false, perr
			}

			return condition(&meta), nil
		})
		switch {
		case err == nil:
			return nil
		// Actor invocations carry errors as wire strings; normalise not-found
		// so callers can rely on errors.Is.
		case strings.HasSuffix(err.Error(), api.ErrInstanceNotFound.Error()):
			return api.ErrInstanceNotFound
		case !targeterrors.IsStalled(err):
			return abe.noWorkerError(err, taskRouter.GetTargetAppID())
		}

		// A stalled actor rejects stream registrations while the stall turn
		// parks holding the turn lock, but the instance is quiescent and its
		// status readable from the store. A condition the instance already
		// reached must resolve (a schedule's wait-for-start racing a fast
		// stall); otherwise re-register with backoff until the stall clears.
		if meta, merr := abe.GetWorkflowMetadata(ctx, id, taskRouter); merr == nil && condition(meta) {
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		wait = min(wait*2, time.Second*5)
	}
}

// PurgeWorkflowState implements backend.Backend.
//
// When router is nil or targets the local app, this is a single-instance
// purge of id (recursive is ignored, the driver walks children itself) and
// returns 1 on success.
//
// When router carries a foreign TargetAppID the instance lives on that app,
// so we delegate via an actor invocation: recursively when recursive is true
// (always the case for cross-app children reached by the recursive purge
// driver), the remote daprd's workflow actor handles its own subtree and
// returns the count. Mirrors the "each app handles its own subtree" model
// that recursive terminate already uses.
//
// The recursive flag is only ever set together with a foreign router (the
// driver walks local descendants itself), so the remote delegation path
// above already covers it and it needs no separate handling here.
func (abe *Actors) PurgeWorkflowState(ctx context.Context, id api.InstanceID, router *protos.TaskRouter, recursive bool, force bool) (int, error) {
	if err := abe.requireActorStateStore(router.GetTargetAppID()); err != nil {
		return 0, err
	}

	start := time.Now()

	count, err := abe.purgeWorkflowState(ctx, id, router, recursive, force)

	elapsed := diag.ElapsedSince(start)
	if err != nil {
		diag.DefaultWorkflowMonitoring.WorkflowOperationEvent(ctx, diag.PurgeWorkflow, diag.StatusFailed, elapsed)
		return 0, err
	}

	diag.DefaultWorkflowMonitoring.WorkflowOperationEvent(ctx, diag.PurgeWorkflow, diag.StatusSuccess, elapsed)
	return count, nil
}

func (abe *Actors) purgeWorkflowState(ctx context.Context, id api.InstanceID, router *protos.TaskRouter, recursive bool, force bool) (int, error) {
	if target := router.GetTargetAppID(); target != "" && target != abe.appID {
		return abe.purgeWorkflowRemote(ctx, id, target, recursive, force)
	}

	if force {
		if err := abe.purgeWorkflowForce(ctx, id); err != nil {
			return 0, err
		}
	} else {
		if err := abe.purgeWorkflow(ctx, id); err != nil {
			return 0, err
		}
	}

	return 1, nil
}

// purgeWorkflowRemote dispatches a purge actor invocation to the workflow
// actor on the target app and decodes the count of instances purged.
func (abe *Actors) purgeWorkflowRemote(ctx context.Context, id api.InstanceID, targetAppID string, recursive bool, force bool) (int, error) {
	actorType, err := abe.targetWorkflowActorType(targetAppID)
	if err != nil {
		return 0, err
	}

	actorRouter, err := abe.actors.Router(ctx)
	if err != nil {
		return 0, err
	}

	if !recursive {
		// Force purge is a backend-local state store operation that the plain
		// purge actor method does not implement.
		if force {
			return 0, errors.New("cross-app purge does not support force without recursive")
		}
		req := internalsv1pb.
			NewInternalInvokeRequest(todo.PurgeWorkflowStateMethod).
			WithActor(actorType, string(id))
		if _, err = actorRouter.Call(ctx, req); err != nil {
			if strings.HasSuffix(err.Error(), api.ErrInstanceNotFound.Error()) {
				return 0, api.ErrInstanceNotFound
			}
			return 0, abe.noWorkerError(err, targetAppID)
		}
		return 1, nil
	}

	req := internalsv1pb.
		NewInternalInvokeRequest(todo.RecursivePurgeWorkflowStateMethod).
		WithActor(actorType, string(id))

	if force {
		req = req.WithMetadata(map[string][]string{
			todo.MetadataPurgeForce: {"true"},
		})
	}

	resp, err := actorRouter.Call(ctx, req)
	if err != nil {
		// Actor invocations carry errors as wire strings, so api.ErrInstanceNotFound
		// from the remote handler arrives unwrapped. Normalise so callers
		// (durabletask-go's recursive driver) can rely on errors.Is.
		if strings.HasSuffix(err.Error(), api.ErrInstanceNotFound.Error()) {
			return 0, api.ErrInstanceNotFound
		}
		return 0, abe.noWorkerError(err, targetAppID)
	}

	respProto := new(protos.PurgeInstancesResponse)
	if err := proto.Unmarshal(resp.GetMessage().GetData().GetValue(), respProto); err != nil {
		return 0, fmt.Errorf("failed to decode recursive purge response: %w", err)
	}
	return int(respProto.GetDeletedInstanceCount()), nil
}

// Start implements backend.Backend
func (abe *Actors) Start(ctx context.Context) error {
	abe.stopped.Store(false)
	abe.detachedLock.Lock()
	abe.detached = detached.New(ctx)
	abe.detachedLock.Unlock()
	if abe.orphans != nil {
		go abe.orphans.run(ctx)
	}
	if abe.rowPurges != nil {
		go abe.rowPurges.run(ctx)
	}
	return nil
}

// Stop implements backend.Backend
func (abe *Actors) Stop(context.Context) error {
	abe.stopped.Store(true)
	abe.swapRegCancel(nil)
	abe.detachedLock.Lock()
	runner := abe.detached
	abe.detached = nil
	abe.detachedLock.Unlock()
	if runner != nil {
		runner.Close()
	}
	return nil
}

// String displays the type information
func (abe *Actors) String() string {
	return "dapr.actors/v1"
}

func (abe *Actors) loadInternalState(ctx context.Context, id api.InstanceID) (*state.State, error) {
	astate, err := abe.actors.State(ctx)
	if err != nil {
		return nil, err
	}
	if astate == nil {
		return nil, messages.ErrActorRuntimeNotFound
	}

	// actor id is workflow instance id. Tamper recovery (appending the
	// terminal failed event) is the orchestrator actor's responsibility, not
	// the read path's — readers surface the verification error to clients
	// and let them detect it.
	wstate, err := state.LoadWorkflowState(ctx, astate, string(id), state.Options{
		AppID:             abe.appID,
		Namespace:         abe.namespace,
		WorkflowActorType: abe.workflowActorType,
		ActivityActorType: abe.activityActorType,
		Signer:            abe.signer,
	})
	if err != nil {
		return nil, err
	}

	if wstate == nil {
		// No such state exists in the state store
		return nil, nil
	}

	return wstate, nil
}

// NextWorkflowWorkItem implements backend.Backend
func (abe *Actors) NextWorkflowWorkItem(ctx context.Context) (*backend.WorkflowWorkItem, error) {
	// Wait for the workflow actor to signal us with some work to do
	wi, err := abe.turns.next(ctx)
	if err != nil {
		return nil, err
	}
	log.Debugf("Actor backend received a workflow task for workflow '%s'.", wi.InstanceID)
	return wi, nil
}

// NextActivityWorkItem implements backend.Backend
func (abe *Actors) NextActivityWorkItem(ctx context.Context) (*backend.ActivityWorkItem, error) {
	// Wait for the activity actor to signal us with some work to do
	select {
	case wi := <-abe.activityWorkItemChan:
		log.Debugf(
			"Actor backend received a [%s#%d] activity task for workflow '%s'.",
			wi.NewEvent.GetTaskScheduled().GetName(),
			wi.NewEvent.GetEventId(),
			wi.InstanceID)

		if abe.orphans != nil {
			abe.orphans.started(wi)
		}
		return wi, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (abe *Actors) ActivityActorType() string {
	return abe.activityActorType
}

func (abe *Actors) WorkflowActorType() string {
	return abe.workflowActorType
}

func (abe *Actors) SetExecutorAvailable(available bool) {
	abe.pendingTasksBackend.SetExecutorAvailable(available)
}

// StartSweep flips executor connectivity to false and starts the sweep of
// the pending tasks, which settled waits for; see the pendingtracker package.
func (abe *Actors) StartSweep() (settled func()) {
	return abe.pendingTasksBackend.StartSweep()
}

// CancelActivityTask implements backend.Backend.
func (abe *Actors) CancelActivityTask(ctx context.Context, instanceID api.InstanceID, taskID int32) error {
	return ignoreUnknownTask(abe.callWithBackoff(ctx, func() error {
		return abe.pendingTasksBackend.CancelActivityTask(ctx, instanceID, taskID)
	}))
}

// CancelWorkflowTask implements backend.Backend.
func (abe *Actors) CancelWorkflowTask(ctx context.Context, instanceID api.InstanceID) error {
	return ignoreUnknownTask(abe.callWithBackoff(ctx, func() error {
		return abe.pendingTasksBackend.CancelWorkflowTask(ctx, instanceID)
	}))
}

// CompleteActivityTask implements backend.Backend. When the activity was
// sent to a worker that advertised
// WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE, it answers only once the
// result is published to the parent workflow; see completeDurably and
// fulfilActivityDurable.
func (abe *Actors) CompleteActivityTask(ctx context.Context, response *protos.ActivityResponse) error {
	ctx = withReceived(ctx, time.Now())
	key := common.ActivityActorID(response.GetInstanceId(), response.GetTaskId())
	return abe.completeDurably(ctx, executor.TaskTypeActivity, key, response.GetCompletionToken(), func() error {
		return abe.pendingTasksBackend.CompleteActivityTask(ctx, response)
	})
}

// CompleteWorkflowTask implements backend.Backend. It answers only once the
// workflow turn computed from the response is saved; see completeDurably.
func (abe *Actors) CompleteWorkflowTask(ctx context.Context, response *protos.WorkflowResponse) error {
	return abe.completeDurably(ctx, executor.TaskTypeWorkflow, response.GetInstanceId(), response.GetCompletionToken(), func() error {
		err := abe.pendingTasksBackend.CompleteWorkflowTask(ctx, response)
		if err == nil {
			abe.maybeDuplicateTurnCompletionForTest(response)
		}
		return err
	})
}

// fulfilDurable hands the turn's Durable to the completion call whose result
// the work item ended in.
func (abe *Actors) fulfilDurable(wi *backend.WorkflowWorkItem) {
	if durable, ok := wi.Properties[todo.DurableProperty].(*todo.Durable); ok {
		abe.durables.Fulfil(executor.TaskTypeWorkflow, string(wi.InstanceID), wi.CompletionToken, durable)
	}
}

// fulfilActivityDurable hands the activity execution's Durable to the
// completion call whose result the work item ended in, when the worker
// advertised WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE on the stream the
// activity was sent on.
//
// Without it the call is answered at once: the wait lasts until the parent
// workflow takes the result, which can be behind a turn that waits for the
// worker. A worker that runs activities and workflows on one bounded pool of
// threads could then block every thread on answers that wait for each other.
func (abe *Actors) fulfilActivityDurable(wi *backend.ActivityWorkItem) {
	if !wi.CompletionWaitsForSave {
		return
	}
	if durable, ok := wi.Properties[todo.DurableProperty].(*todo.Durable); ok {
		key := common.ActivityActorID(string(wi.InstanceID), wi.NewEvent.GetEventId())
		abe.durables.Fulfil(executor.TaskTypeActivity, key, wi.CompletionToken, durable)
	}
}

func isUnknownTask(err error) bool {
	return api.IsUnknownTaskIDError(err) || api.IsUnknownInstanceIDError(err)
}

func ignoreUnknownTask(err error) error {
	if isUnknownTask(err) {
		log.Warnf("Ignoring complete task which no longer exists: %s", err)
		return nil
	}
	return err
}

// callWithBackoff retries fn until it succeeds, or fails with an error that
// a retry cannot fix. An unknown task is returned as is.
func (abe *Actors) callWithBackoff(ctx context.Context, fn func() error) error {
	return backoff.Retry(func() error {
		err := fn()

		switch {
		case err == nil:
			return nil

		case isUnknownTask(err), errors.Is(err, local.ErrAmbiguousCompletion):
			return backoff.Permanent(err)

		case abe.stopped.Load():
			return backoff.Permanent(err)

		case ctx.Err() == nil:
			log.Warnf("error completing activity task: %v, retrying...", err)
		}

		return err
	}, backoff.WithContext(
		backoff.NewExponentialBackOff(
			backoff.WithMaxInterval(3*time.Second),
			backoff.WithRandomizationFactor(0.3),
		), ctx))
}

// OnActivityCompletion implements backend.CompletionCallbackBackend, flipping
// the durabletask worker onto its event-driven completion path: the app
// roundtrip no longer parks a waiter goroutine per in-flight work item. The
// registration is mirrored into activityExecs so the activity target's
// stale-claim eviction can tell a live execution from a lost work item. The
// callback contract keeps registrations armed across deliveries (a stale
// completion token is discarded downstream and the arbiter keeps waiting),
// so held must NOT be released per delivery: it is released only by the
// returned closure, which durabletask invokes exactly once at settlement
// (accepted delivery or abandonment), keeping held-liveness congruent with
// the armed registration.
func (abe *Actors) OnActivityCompletion(request *protos.ActivityRequest, cb func(*protos.ActivityResponse, error)) func() {
	key := activityExecutionKey(request.GetWorkflowInstance().GetInstanceId(), request.GetTaskId())
	release := abe.activityExecs.add(key)
	dereg := abe.pendingTasksBackend.OnActivityCompletion(request, func(resp *protos.ActivityResponse, err error) {
		if abe.dropActivityCompletionForTest() {
			// The injection models the engine losing the work item (host
			// death, registration gone), so the held mirror must drop with
			// it: stale-claim eviction is exactly the rescue under test.
			release()
			log.Warnf("TEST INJECTION: dropping activity completion delivery for instance '%s' task %d", request.GetWorkflowInstance().GetInstanceId(), request.GetTaskId())
			return
		}
		if err == nil {
			// Handshake with the owner execution before this delivery can
			// settle the registration (settlement releases held): mark the
			// owner call resolving so the gap between release and the
			// owner's own callback hop cannot be misread as a stale claim.
			// A discarded stale delivery resolves early, which is benign:
			// held stays true while the registration remains armed. Error
			// deliveries must not resolve: no owner callback follows, and
			// a resolving mark would suppress the eviction that unsticks a
			// genuinely lost execution.
			abe.activityExecs.resolve(key)
		}
		cb(resp, err)
	})
	return func() {
		release()
		dereg()
	}
}

// ActivityExecutionHeld reports whether the engine on this host currently
// holds a completion registration for the given activity work item; wired
// into the activity target as its stale-claim liveness oracle.
// RegisterActivityResolver wires the owner execution's resolve hook into
// the completion waiter's pre-release handshake; see registerResolver.
func (abe *Actors) RegisterActivityResolver(instanceID string, taskID int32, resolve func()) func() {
	return abe.activityExecs.registerResolver(instanceID, taskID, resolve)
}

func (abe *Actors) ActivityExecutionHeld(instanceID string, taskID int32) bool {
	return abe.activityExecs.heldFor(instanceID, taskID)
}

func (abe *Actors) dropActivityCompletionForTest() bool {
	budget := testDropActivityCompletions()
	if budget == 0 {
		return false
	}
	return abe.droppedCompletions.Add(1) <= budget
}

// maybeDuplicateTurnCompletionForTest re-delivers the given workflow-turn
// completion once, after a short delay, when the test-only
// DAPR_WORKFLOW_TEST_DUPLICATE_TURN_COMPLETIONS budget allows. See
// testDuplicateTurnCompletions.
func (abe *Actors) maybeDuplicateTurnCompletionForTest(response *protos.WorkflowResponse) {
	budget := testDuplicateTurnCompletions()
	if budget == 0 || abe.duplicatedTurnCompletions.Add(1) > budget {
		return
	}
	dup := proto.Clone(response).(*protos.WorkflowResponse)
	log.Warnf("TEST INJECTION: re-delivering workflow turn completion for instance '%s'", dup.GetInstanceId())
	go func() {
		time.Sleep(150 * time.Millisecond)
		if err := abe.pendingTasksBackend.CompleteWorkflowTask(context.Background(), dup); err != nil {
			log.Warnf("TEST INJECTION: duplicate turn completion delivery failed: %v", err)
		}
	}()
}

// OnWorkflowTaskCompletion implements backend.CompletionCallbackBackend.
func (abe *Actors) OnWorkflowTaskCompletion(request *protos.WorkflowRequest, cb func(*protos.WorkflowResponse, error)) func() {
	return abe.pendingTasksBackend.OnWorkflowTaskCompletion(request, cb)
}

func (abe *Actors) ListInstanceIDs(ctx context.Context, req *protos.ListInstanceIDsRequest) (*protos.ListInstanceIDsResponse, error) {
	if err := abe.requireActorStateStore(abe.appID); err != nil {
		return nil, err
	}

	resp, err := list.ListInstanceIDs(ctx, list.ListOptions{
		StoreResolver:     abe.actors.StateStoreResolver(),
		WorkflowActorType: abe.workflowActorType,
		AppID:             abe.appID,
		PageSize:          req.PageSize,
		ContinuationToken: req.ContinuationToken,
		IDPrefix:          req.GetInstanceIdPrefix(),
	})
	if err != nil {
		return nil, err
	}

	return &protos.ListInstanceIDsResponse{
		InstanceIds:       resp.Keys,
		ContinuationToken: resp.ContinuationToken,
	}, nil
}

func (abe *Actors) GetInstanceHistory(ctx context.Context, req *protos.GetInstanceHistoryRequest) (*protos.GetInstanceHistoryResponse, error) {
	ss, err := abe.actors.State(ctx)
	if err != nil {
		return nil, err
	}
	if ss == nil {
		return nil, messages.ErrActorRuntimeNotFound
	}

	resp, err := state.LoadWorkflowState(ctx, ss, req.GetInstanceId(), state.Options{
		AppID:             abe.appID,
		Namespace:         abe.namespace,
		WorkflowActorType: abe.workflowActorType,
		ActivityActorType: abe.activityActorType,
		Signer:            abe.signer,
	})
	if err != nil {
		return nil, err
	}

	if resp == nil {
		return nil, status.Errorf(codes.NotFound, "workflow instance '%s' not found", req.GetInstanceId())
	}

	return &protos.GetInstanceHistoryResponse{Events: resp.History}, nil
}

func (abe *Actors) purgeWorkflow(ctx context.Context, id api.InstanceID) error {
	req := internalsv1pb.
		NewInternalInvokeRequest(todo.PurgeWorkflowStateMethod).
		WithActor(abe.workflowActorType, string(id))

	router, err := abe.actors.Router(ctx)
	if err != nil {
		return err
	}

	_, err = router.Call(ctx, req)
	if err != nil {
		return abe.noWorkerError(err, "")
	}

	return nil
}

const forcePurgeHaltTimeout = 10 * time.Second

func (abe *Actors) purgeWorkflowForce(ctx context.Context, id api.InstanceID) error {
	log.Warnf("Force purging workflow state of '%s'. This can cause corruption if the workflow is being processed, and a workflow actor resident on another host is not evicted", id.String())

	// Evict the resident actors first: deactivation takes the turn lock, so
	// the purge is ordered after any in-flight turn commits and the load
	// below covers what that turn wrote.
	abe.haltPurgedActors(ctx, id)

	astate, err := abe.actors.State(ctx)
	if err != nil {
		return err
	}
	if astate == nil {
		return messages.ErrActorRuntimeNotFound
	}

	s, err := state.LoadWorkflowState(ctx, astate, id.String(), state.Options{
		AppID:               abe.appID,
		Namespace:           abe.namespace,
		WorkflowActorType:   abe.workflowActorType,
		ActivityActorType:   abe.activityActorType,
		Signer:              abe.signer,
		AllowMissingEntries: true,
	})
	if err != nil {
		// Force purge is the escape hatch for instances that cannot be
		// handled normally, which includes tampered or misconfigured signed
		// state: purge the loaded rows anyway rather than refusing.
		var verifyErr *staterrors.VerificationError
		var configErr *staterrors.ConfigurationError
		if s == nil || (!errors.As(err, &verifyErr) && !errors.As(err, &configErr)) {
			return err
		}
		log.Warnf("Force purging workflow '%s' whose state failed signature verification or signing configuration checks: %v", id.String(), err)
	}
	// A force purged instance gives its ordering key back, in whatever
	// status: a purged instance can never report that it completed.
	if opts := s.OrderingOptions(); opts != nil {
		router, rerr := abe.actors.Router(ctx)
		if rerr != nil {
			return rerr
		}
		if _, rerr = ordering.Call(ctx, router, abe.orderingActorType, ordering.DoneMethod, opts.GetKey(), ordering.DoneRequest{
			Entry:   ordering.Entry{InstanceID: id.String(), CreateExecutionID: s.Ordering.GetCreateExecutionId()},
			Outcome: ordering.OutcomePurged,
		}); rerr != nil {
			return rerr
		}
	}

	reminders, err := abe.actors.Reminders(ctx)
	if err != nil {
		return err
	}

	sched, err := reminders.Scheduler()
	if err != nil {
		return err
	}

	deleteReminders := []concurrency.Runner{
		func(ctx context.Context) error {
			return common.DeleteRemindersWithRetry(ctx, sched, &actorsapi.DeleteRemindersByActorIDRequest{
				ActorType:       abe.workflowActorType,
				ActorID:         id.String(),
				MatchIDAsPrefix: false,
			})
		},
		func(ctx context.Context) error {
			return common.DeleteRemindersWithRetry(ctx, sched, &actorsapi.DeleteRemindersByActorIDRequest{
				ActorType:       abe.activityActorType,
				ActorID:         id.String() + "::",
				MatchIDAsPrefix: true,
			})
		},
		func(ctx context.Context) error {
			return common.DeleteRemindersWithRetry(ctx, sched, &actorsapi.DeleteRemindersByActorIDRequest{
				ActorType:       abe.retentionerActorType,
				ActorID:         id.String(),
				MatchIDAsPrefix: false,
			})
		},
	}

	// No rows: the instance never existed, or an earlier purge deleted its
	// rows but failed to delete its reminders. Remove whatever is left in the
	// scheduler, so force purge stays the escape hatch for that state, and
	// report the instance as not found.
	if s == nil {
		if err = concurrency.Join(ctx, deleteReminders...); err != nil {
			return err
		}
		return api.ErrInstanceNotFound
	}

	req, err := s.GetPurgeRequest(id.String())
	if err != nil {
		return err
	}

	if err = abe.deletePurged(ctx, id, s.History, func(ctx context.Context) error {
		return astate.TransactionalStateOperation(ctx, true, req, false)
	}, deleteReminders); err != nil {
		return err
	}

	// Evict again now the rows are gone: a call that reached the actor
	// between the first eviction and the delete loaded the instance back into
	// a cache. An actor activated from here on finds no state.
	abe.haltPurgedActors(ctx, id)

	return nil
}

// deletePurged runs the deletes of a force purge, and queues the report rows
// of the instance's tasks once its state rows are deleted, whatever the
// reminder deletes did: a retry of the purge finds no instance.
func (abe *Actors) deletePurged(ctx context.Context, id api.InstanceID, history []*protos.HistoryEvent, deleteState concurrency.Runner, deleteReminders []concurrency.Runner) error {
	var rowsDeleted atomic.Bool
	err := concurrency.Join(ctx, append(deleteReminders, func(ctx context.Context) error {
		if err := deleteState(ctx); err != nil {
			return err
		}
		rowsDeleted.Store(true)
		return nil
	})...)
	if rowsDeleted.Load() {
		abe.rowPurges.add(id.String(), report.LocalTaskIDs(history, abe.appID), time.Now())
	}
	return err
}

// haltPurgedActors evicts this instance's workflow actor from this host and,
// when placement hosts it on another daprd, from that daprd too: a force
// purge runs wherever it was received, and an owner left resident keeps
// serving the purged instance from its cache. Best effort: force purge is
// the escape hatch for wedged instances, so a halt that cannot take the turn
// lock in time is logged and the purge proceeds. Activity actors are left
// alone: their result lands on a cold workflow actor that finds no state, and
// halting them spawns claim guards that would write after the purge.
// The two target different daprds, so they run side by side and share one
// halt budget rather than adding up.
func (abe *Actors) haltPurgedActors(ctx context.Context, id api.InstanceID) {
	var wg sync.WaitGroup
	wg.Go(func() { abe.haltLocalActor(ctx, id) })
	wg.Go(func() { abe.evictRemoteActor(ctx, id) })
	wg.Wait()
}

// haltLocalActor deactivates the workflow actor if it is resident on this
// host, through the actor itself so no table-wide lock is held while it waits
// for an in-flight turn. It runs whatever placement says: during a placement
// change the actor can still be resident here while another daprd owns it.
func (abe *Actors) haltLocalActor(ctx context.Context, id api.InstanceID) {
	atable, err := abe.actors.Table(ctx)
	if err != nil || atable == nil {
		return
	}
	if !atable.ActorExists(abe.workflowActorType, id.String()) {
		return
	}
	target, err := atable.GetOrCreate(ctx, abe.workflowActorType, id.String())
	if err != nil {
		log.Warnf("Force purge of '%s': cannot resolve the workflow actor to evict: %v", id, err)
		return
	}
	hctx, cancel := context.WithTimeout(ctx, forcePurgeHaltTimeout)
	defer cancel()
	if wd, ok := target.(interface{ DeactivateWorkflowDriven(context.Context) error }); ok {
		err = wd.DeactivateWorkflowDriven(hctx)
	} else {
		err = target.Deactivate(hctx)
	}
	if err != nil {
		log.Warnf("Force purge of '%s': failed to halt the resident actor, stale in-memory state remains until the next write or idle reap: %v", id, err)
	}
}

// evictRemoteActor asks the daprd placement names as the workflow actor's
// owner to deactivate it, when that is another daprd. An owner that predates
// the eviction method refuses it, and its cache stays until the next write or
// idle reap, as before.
func (abe *Actors) evictRemoteActor(ctx context.Context, id api.InstanceID) {
	placement, err := abe.actors.Placement(ctx)
	if err != nil {
		log.Warnf("Force purge of '%s': cannot look up the workflow actor's owner to evict it: %v", id, err)
		return
	}
	if placement == nil {
		// No placement: no other daprd can host the actor.
		return
	}

	hctx, cancel := context.WithTimeout(ctx, forcePurgeHaltTimeout)
	defer cancel()

	lar, _, lcancel, err := placement.LookupActor(hctx, &actorsapi.LookupActorRequest{
		ActorType: abe.workflowActorType,
		ActorID:   id.String(),
	})
	if lcancel != nil {
		lcancel(nil)
	}
	if errors.Is(err, messages.ErrActorNoAddress) {
		// No daprd hosts the workflow actor type, as with no worker connected
		// and staged operations off: there is no cache to evict.
		log.Debugf("Force purge of '%s': no daprd hosts the workflow actor, nothing to evict: %v", id, err)
		return
	}
	if err != nil {
		log.Warnf("Force purge of '%s': cannot look up the workflow actor's owner to evict it: %v", id, err)
		return
	}
	if lar.Local {
		return
	}

	router, err := abe.actors.Router(hctx)
	if err != nil || router == nil {
		log.Warnf("Force purge of '%s': cannot reach the workflow actor's owner to evict it: %v", id, err)
		return
	}

	req := internalsv1pb.
		NewInternalInvokeRequest(todo.EvictWorkflowMethod).
		WithActor(abe.workflowActorType, id.String())
	if _, err := router.Call(hctx, req); err != nil {
		log.Warnf("Force purge of '%s': failed to evict the workflow actor on the daprd that owns it, stale in-memory state remains there until the next write or idle reap: %v", id, err)
	}
}
