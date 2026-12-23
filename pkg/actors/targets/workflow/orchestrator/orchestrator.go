/*
Copyright 2024 The Dapr Authors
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
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/lock"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/messages"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/ordering"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/signing"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.actors.targets.orchestrator")

// EventSink is handed a workflow's metadata after every save of its state,
// the one that creates it included, with the tags of its ExecutionStarted
// event, which the metadata does not carry. tags is the event's own map and
// must not be modified.
type EventSink func(ometa *backend.WorkflowMetadata, tags map[string]string)

type orchestrator struct {
	*factory

	actorID string

	state  *wfenginestate.State
	rstate *backend.WorkflowRuntimeState
	ometa  *backend.WorkflowMetadata

	activityResultAwaited atomic.Bool
	// cachedExecutionID is the execution ID of the instance the cache last
	// held as the store held it, nil when it held none, so a load after the
	// cache was dropped can tell whether the store still holds that instance.
	// See cacheDurable and releaseReplacedInstance.
	cachedExecutionID *string
	// pinnedFallback holds the fallback state read once at the start of an
	// invoked method, nil outside one (see pinFallback).
	pinnedFallback atomic.Pointer[bool]
	// settled lets a wake-up of a completed instance ack after one read of
	// its metadata, parent-notify and first history rows (see
	// settledTerminal). Any save rewrites the metadata row and fails that
	// check, including the paths that bypass executeMethod (fold submits,
	// activity-result reminders). Only touched under the turn lock.
	settled *settledTerminal
	// janitorAsserted tracks whether the per-instance janitor backstop
	// reminder was ensured this actor residency (WorkflowsFastPath).
	janitorAsserted atomic.Bool

	// outboxKicked asks the running outbox delivery to read the outbox
	// again, for events a turn added after it took its copy, and
	// outboxBusy is set while a delivery runs (see outbox.go).
	outboxKicked atomic.Bool
	outboxBusy   atomic.Bool
	// ended counts the tombstones, purges and replacements of this actor's
	// workflow, each moved under the turn lock. A delivery stops when it
	// changes, as an execution that ended delivers nothing more.
	ended atomic.Uint64
	// Drive-loop state (see wake.go localDrive/driveLoop): driveNotify is a
	// buffered-1 coalescing notification channel, driveRunning guards the
	// single loop, driveName carries the reminder name of the latest wake.
	driveNotify  chan struct{}
	driveRunning atomic.Bool
	driveName    atomic.Pointer[string]

	// lastActive is the UnixNano of the most recent turn-lock acquisition,
	// stamped for the factory idle reaper. Also stamped at creation so a fresh
	// actor is never reaped before its first turn.
	lastActive atomic.Int64
	// inTurn counts currently-held turn locks (0 or 1 plus queued stream
	// claims): the reaper must never deactivate an actor mid-turn, and
	// lastActive alone cannot show that once a turn (an app roundtrip of
	// arbitrary length) outlives the idle TTL.
	inTurn atomic.Int32
	// lockWaiters counts invocations blocked on the turn lock.
	lockWaiters atomic.Int32
	// foldPending holds sender-retried completions awaiting their folding
	// turn (WorkflowsFastPath; see fold.go). INVARIANT: only touched
	// while holding the per-actor turn lock (submit, turn, janitor,
	// Deactivate all hold it); waiters read their own done channel lock-free.
	foldPending []*foldEntry
	// janitorIdleFires counts consecutive no-op janitor fires, driving the
	// exponential backoff of the stale-cache store probe in runJanitor.
	// Reset by any recovery action or a normal turn. Guarded by the actor
	// turn lock like every janitor field.
	janitorIdleFires int

	// janitorRedispatchedGen is the state generation janitorRedispatched
	// was built against: a ContinueAsNew generation reuses task IDs from
	// zero, so a stale map would skip a new task's first local re-dispatch.
	janitorRedispatchedGen uint64

	// janitorRedispatched records the task IDs of TaskScheduled events the
	// janitor re-dispatched this residency, so a task still unresolved at the
	// NEXT fire escalates to the durable run-activity reminder instead of
	// re-arming the unverifiable local drive (see redispatchActivities).
	// INVARIANT: only touched by janitor fires, which hold the turn lock.
	janitorRedispatched map[int32]struct{}

	// janitorEscalated records, per task ID, the TaskScheduled event whose
	// re-dispatch escalated to the durable run-activity reminder this
	// residency, so the turn that commits the task's resolution can reap the
	// reminder (the resolving execution never knew it existed; see
	// reapEscalatedCompletions). Same guard and generation scope as
	// janitorRedispatched.
	janitorEscalated map[int32]*backend.HistoryEvent
	// lastStartRedrive is the UnixNano of the most recent overdue pending
	// start re-drive.
	lastStartRedrive atomic.Int64
	lock             *lock.Stallable
	closed           atomic.Bool
	// wg tracks in-flight invocations. Add only through enter, so every Add
	// is ordered before Deactivate's Wait.
	wg         sync.WaitGroup
	retireLock sync.Mutex
	retired    bool

	streamFns map[int64]*streamFn
	streamIDx int64

	signing  *signing.Signing
	messages *messages.Messages
	ordering *ordering.Ordering
}

type streamFn struct {
	fn    func(*internalsv1pb.InternalInvokeResponse) (bool, error)
	errCh chan error
	done  atomic.Bool
}

// InvokeMethod implements actors.InternalActor
func (o *orchestrator) InvokeMethod(ctx context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
	// An eviction deactivates this actor, which waits for every registered
	// invocation to finish, so it must not register itself as one.
	if req.GetMessage().GetMethod() == todo.EvictWorkflowMethod {
		return o.evict(ctx, req)
	}

	if err := o.enter("method"); err != nil {
		return nil, fmt.Errorf("failed to invoke method for workflow '%s': %w", o.actorID, err)
	}
	defer o.wg.Done()

	// The completions fold manages its own lock lifecycle (early release
	// before waiting on the folding turn's commit; see fold.go).
	if o.localFastPath() && req.GetMessage().GetMethod() == todo.AddWorkflowEventMethod {
		return o.invokeAddEventFold(ctx, req)
	}

	unlock, err := o.contextLockMeasured(ctx, "method")
	if err != nil {
		return nil, fmt.Errorf("failed to invoke method for workflow '%s': %w", o.actorID, err)
	}
	defer unlock()

	return o.handleInvoke(ctx, req)
}

// InvokeReminder implements actors.InternalActor
func (o *orchestrator) InvokeReminder(ctx context.Context, reminder *actorapi.Reminder) error {
	// Delivery takes the turn lock only to read and record the outbox, so it
	// runs outside the lock below. One delivery runs at a time: while the
	// background one runs, this fails so the scheduler fires it again. The
	// scheduler retries a FailedPrecondition without logging an error.
	if reminder.Name == reminderNameEventNotify {
		if !o.outboxBusy.CompareAndSwap(false, true) {
			return status.Errorf(codes.FailedPrecondition, "outbox delivery already running for workflow '%s'", o.actorID)
		}
		err := o.drainOutbox(ctx, true)
		o.outboxBusy.Store(false)
		// A kick that came during this delivery left it to this call.
		if o.outboxKicked.Load() {
			o.kickOutbox()
		}
		return err
	}

	if err := o.enter("reminder"); err != nil {
		return fmt.Errorf("failed to invoke reminder for workflow '%s': %w", o.actorID, err)
	}
	defer o.wg.Done()

	unlock, err := o.contextLockMeasured(ctx, "reminder")
	if err != nil {
		return fmt.Errorf("failed to invoke reminder for workflow '%s': %w", o.actorID, err)
	}
	defer unlock()

	o.dropFallbackCache(ctx)
	return o.handleReminder(ctx, reminder)
}

// contextLockMeasured acquires the per-actor turn lock and records the wait
// as the lock_wait histogram (sampled 1-in-16), splitting observed
// invocation latency into queueing vs turn body. While it waits it counts in
// the pending actor calls gauge, as the app actor lock does.
func (o *orchestrator) contextLockMeasured(ctx context.Context, kind string) (context.CancelFunc, error) {
	diag.DefaultMonitoring.ReportActorPendingCalls(o.actorType, 1)
	defer diag.DefaultMonitoring.ReportActorPendingCalls(o.actorType, -1)
	o.lockWaiters.Add(1)
	defer o.lockWaiters.Add(-1)

	if o.lockWaitSample.Add(1)%16 != 0 {
		unlock, err := o.lock.ContextLock(ctx)
		if err != nil {
			return unlock, err
		}
		return o.turnHeld(unlock), nil
	}
	start := time.Now()
	unlock, err := o.lock.ContextLock(ctx)
	elapsed := float64(time.Since(start)) / float64(time.Millisecond)
	if err != nil {
		return unlock, err
	}
	diag.DefaultWorkflowMonitoring.WorkflowLockWait(ctx, kind, elapsed)
	return o.turnHeld(unlock), nil
}

func (o *orchestrator) turnHeld(unlock context.CancelFunc) context.CancelFunc {
	o.lastActive.Store(time.Now().UnixNano())
	o.inTurn.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			o.lastActive.Store(time.Now().UnixNano())
			o.inTurn.Add(-1)
		})
		unlock()
	}
}

// InvokeTimer implements actors.InternalActor
func (o *orchestrator) InvokeTimer(ctx context.Context, reminder *actorapi.Reminder) error {
	return errors.New("timers are not implemented")
}

func (o *orchestrator) InvokeStream(ctx context.Context, req *internalsv1pb.InternalInvokeRequest, stream func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
	if err := o.enter("stream"); err != nil {
		return fmt.Errorf("failed to invoke stream for workflow '%s': %w", o.actorID, err)
	}
	defer o.wg.Done()

	o.holdStreamUntilRetiredForTest(ctx)

	unlock, err := o.contextLockMeasured(ctx, "stream")
	if err != nil {
		return fmt.Errorf("failed to invoke stream for workflow '%s': %w", o.actorID, err)
	}

	o.dropFallbackCache(ctx)

	var ok bool
	ok, err = o.handleStream(ctx, req, stream, unlock)
	if !ok {
		unlock()
	}
	return err
}

// enter registers an invocation, or fails closed once Deactivate has run. On
// nil the caller must call o.wg.Done.
func (o *orchestrator) enter(kind string) error {
	o.retireLock.Lock()
	defer o.retireLock.Unlock()
	if o.retired {
		return targeterrors.NewClosed(kind)
	}
	o.wg.Add(1)
	return nil
}

// isRetired reports whether Deactivate has run.
func (o *orchestrator) isRetired() bool {
	o.retireLock.Lock()
	defer o.retireLock.Unlock()
	return o.retired
}

// holdStreamsForTest is a test-only fault injection: the first
// DAPR_WORKFLOW_TEST_HOLD_STREAMS_UNTIL_RETIRED streams wait until Deactivate
// retires the actor, and only then take its lock, so the lock refuses them as
// closed. This makes a stream always lose the race with the deactivation
// that follows a completed workflow. Not a supported production knob.
var holdStreamsForTest = common.TestBudget("DAPR_WORKFLOW_TEST_HOLD_STREAMS_UNTIL_RETIRED")

func (o *orchestrator) holdStreamUntilRetiredForTest(ctx context.Context) {
	if !holdStreamsForTest() {
		return
	}
	log.Warnf("TEST INJECTION: holding the stream of workflow '%s' until the actor is retired", o.actorID)
	t := time.NewTicker(time.Millisecond)
	defer t.Stop()
	for !o.isRetired() {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type deactivationReason int

const (
	deactivationReasonActorLifecycle deactivationReason = iota
	deactivationReasonWorkflowDriven
)

// DeactivateActor implements actors.InternalActor
func (o *orchestrator) Deactivate(ctx context.Context) error {
	return o.deactivateWithReason(ctx, deactivationReasonActorLifecycle)
}

// DeactivateWorkflowDriven deactivates the actor for a workflow-driven reason
// (such as force purge), closing active streams without marking them as
// transient actor-lifecycle interruptions.
func (o *orchestrator) DeactivateWorkflowDriven(ctx context.Context) error {
	return o.deactivateWithReason(ctx, deactivationReasonWorkflowDriven)
}

func (o *orchestrator) deactivateWithReason(ctx context.Context, reason deactivationReason) error {
	unlock, err := o.lock.ContextLock(ctx)
	if targeterrors.IsStalled(err) {
		// The actor is parked in the stall hold; wake it so its invocation
		// returns and releases the lock, then take the lock to deactivate.
		o.lock.ReleaseStall()
		unlock, err = o.lock.ContextLock(ctx)
	}
	// A retired object's lock is closed but free, so a second caller either
	// takes it or is refused as closed, at random. Either way the teardown
	// ran already, and the table may hold a fresh actor under this ID by
	// now: deactivating again is a no-op.
	if err != nil {
		if o.isRetired() {
			return nil
		}
		return fmt.Errorf("failed to deactivate workflow '%s': %w", o.actorID, err)
	}
	defer unlock()

	if o.isRetired() {
		return nil
	}

	o.table.Delete(o.actorID)
	o.invalidateCachedState()
	// Mark retired before closing the lock: a concurrent Deactivate refused
	// as closed must see the actor as retired, not report a failure.
	o.retireLock.Lock()
	o.retired = true
	o.retireLock.Unlock()
	o.lock.Close()
	o.foldFlush()
	closeErr := targeterrors.NewClosed("deactivated")
	if reason == deactivationReasonActorLifecycle {
		closeErr = targeterrors.NewClosedUnavailable("deactivated")
	}
	for _, stream := range o.streamFns {
		stream.errCh <- closeErr
	}
	clear(o.streamFns)
	o.signing.Reset()
	o.wg.Wait()

	return nil
}

// Key returns the key for this unique actor.
func (o *orchestrator) Key() string {
	return o.actorType + actorapi.DaprSeparator + o.actorID
}

// Type returns the type for this unique actor.
func (o *orchestrator) Type() string {
	return o.actorType
}

// ID returns the ID for this unique actor.
func (o *orchestrator) ID() string {
	return o.actorID
}
