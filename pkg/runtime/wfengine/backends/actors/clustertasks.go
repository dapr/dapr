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
package actors

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/dapr/dapr/pkg/actors"
	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
)

type ClusterTasksBackendOptions struct {
	Actors            actors.Interface
	ExecutorActorType string
	Pending           *pending.Pending
	// Durables receives the outcome a forwarded completion's owner reports;
	// see completeTask. Optional.
	Durables *todo.Durables
}

// ClusterTasksBackend rendezvouses pending work-item waiters with the
// completions reported by the application when daprd runs behind a load
// balancer (WorkflowsClusteredDeployment): the completion RPC can land on any
// daprd, not necessarily the one hosting the pending work item.
//
// The waiter always runs on the daprd hosting the workflow or activity actor,
// and it registers in the process-local pending map. The executor rendezvous
// actor shares its actor ID with the waiter's actor (the workflow instance ID
// for workflow tasks, the activity actor ID for activity tasks), so
// placement resolves it to the waiter's host: a completion arriving on
// another daprd is forwarded via a single executor actor call and delivered
// into the pending map in-process. The watch-stream path on the executor
// actor is kept as a fallback for waiters whose executor actor is not local
// (legacy-format activity reminders created by pre-upgrade daprds, placement
// disagreement windows).
type ClusterTasksBackend struct {
	actors            actors.Interface
	executorActorType string
	pending           *pending.Pending
	durables          *todo.Durables

	// forcedWatchFallbacks counts DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK
	// injections.
	forcedWatchFallbacks atomic.Int64
	// cutWatchResults counts DAPR_WORKFLOW_TEST_CUT_WATCH_RESULTS
	// injections.
	cutWatchResults atomic.Int64
	// remoteAtDispatch counts DAPR_WORKFLOW_TEST_REMOTE_AT_DISPATCH
	// injections.
	remoteAtDispatch atomic.Int64

	// watchOnly counts, by pending key, the waits of this daprd that are not
	// in the pending map and wait on the watch stream alone: those of the
	// DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK injection. Guarded by
	// watchOnlyLock.
	watchOnly     map[string]int
	watchOnlyLock sync.Mutex
}

// trackWatchOnly counts a wait on the watch stream alone under pk until the
// returned func is called.
func (be *ClusterTasksBackend) trackWatchOnly(pk string) func() {
	be.watchOnlyLock.Lock()
	defer be.watchOnlyLock.Unlock()
	if be.watchOnly == nil {
		be.watchOnly = make(map[string]int)
	}
	be.watchOnly[pk]++
	var once sync.Once
	return func() {
		once.Do(func() {
			be.watchOnlyLock.Lock()
			defer be.watchOnlyLock.Unlock()
			if be.watchOnly[pk]--; be.watchOnly[pk] <= 0 {
				delete(be.watchOnly, pk)
			}
		})
	}
}

// watchingOnly reports whether a wait under pk waits on the watch stream
// alone.
func (be *ClusterTasksBackend) watchingOnly(pk string) bool {
	be.watchOnlyLock.Lock()
	defer be.watchOnlyLock.Unlock()
	return be.watchOnly[pk] > 0
}

// remoteAtDispatchForTest reports whether this activity wait must find its
// executor key on another daprd when it registers, under
// DAPR_WORKFLOW_TEST_REMOTE_AT_DISPATCH.
func (be *ClusterTasksBackend) remoteAtDispatchForTest(taskType, key string) bool {
	budget := testRemoteAtDispatch()
	if budget == 0 || taskType != executor.TaskTypeActivity || be.remoteAtDispatch.Add(1) > budget {
		return false
	}
	log.Warnf("TEST INJECTION: treating the executor key of activity task '%s' as on another daprd at registration", key)
	return true
}

// cutWatchResultForTest reports whether this watch stream must drop the
// completion it received, under DAPR_WORKFLOW_TEST_CUT_WATCH_RESULTS.
func (be *ClusterTasksBackend) cutWatchResultForTest() bool {
	budget := testCutWatchResults()
	return budget != 0 && be.cutWatchResults.Add(1) <= budget
}

// errWrongTaskType reports a watch delivery for the colliding other task type
// (a workflow instance ID equal to an activity actor ID). It is not for this
// waiter, whose own completion can still come.
var errWrongTaskType = errors.New("completion for another task type")

// forceWatchFallbackForTest reports whether this completion wait must use the
// watch-stream fallback under DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK.
func (be *ClusterTasksBackend) forceWatchFallbackForTest() bool {
	budget := testForceWatchFallback()
	return budget != 0 && be.forcedWatchFallbacks.Add(1) <= budget
}

func NewClusterTasksBackend(opts ClusterTasksBackendOptions) (*ClusterTasksBackend, error) {
	if opts.Pending == nil {
		// A silently defaulted map would deliver into a different instance
		// than the executor actor factory's, losing every cross-daprd
		// completion; fail fast at construction instead.
		return nil, errors.New("pending rendezvous is required and must be the same instance passed to executor.Options.Pending")
	}
	return &ClusterTasksBackend{
		actors:            opts.Actors,
		executorActorType: opts.ExecutorActorType,
		pending:           opts.Pending,
		durables:          opts.Durables,
	}, nil
}

func (be *ClusterTasksBackend) CompleteActivityTask(ctx context.Context, resp *protos.ActivityResponse) error {
	key := common.ActivityActorID(
		resp.GetInstanceId(),
		resp.GetTaskId(),
	)

	data, err := proto.Marshal(resp)
	if err != nil {
		return err
	}

	return be.completeTask(ctx, executor.TaskTypeActivity, key, resp.GetCompletionToken(), data)
}

func (be *ClusterTasksBackend) CancelActivityTask(ctx context.Context, id api.InstanceID, taskID int32) error {
	key := common.ActivityActorID(
		string(id),
		taskID,
	)

	return be.cancelTask(ctx, executor.TaskTypeActivity, key)
}

func (be *ClusterTasksBackend) CompleteWorkflowTask(ctx context.Context, resp *protos.WorkflowResponse) error {
	data, err := proto.Marshal(resp)
	if err != nil {
		return err
	}

	return be.completeTask(ctx, executor.TaskTypeWorkflow, resp.GetInstanceId(), resp.GetCompletionToken(), data)
}

func (be *ClusterTasksBackend) CancelWorkflowTask(ctx context.Context, id api.InstanceID) error {
	return be.cancelTask(ctx, executor.TaskTypeWorkflow, string(id))
}

// completeTask delivers a completion to the waiter registered for key. When
// the waiter lives on this daprd its pending-map entry is completed
// in-process; otherwise the completion is forwarded via the executor actor,
// which placement resolves to the waiter's host. Pending entries are
// namespaced by task type: the executor actor ID space is shared between
// workflow and activity tasks and instance IDs may collide with activity
// keys (see executor.PendingKey).
//
// The executor actor answers a forwarded completion once its result is
// saved, and reports whether it was. That outcome is handed to the
// completion call through durables, as if the result had been delivered
// here. The call makes one attempt, so that the completion call sees every
// failed attempt and can tell that a retry may follow a delivery whose
// answer was lost; see completeDurably.
func (be *ClusterTasksBackend) completeTask(ctx context.Context, taskType, key, token string, data []byte) error {
	if be.pending.Deliver(executor.PendingKey(taskType, key), data) {
		diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, taskType, diag.CompletionRouteCompleteLocal)
		return nil
	}

	router, err := be.actors.Router(ctx)
	if err != nil {
		return err
	}

	req := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodComplete).
		WithActor(be.executorActorType, key).
		WithData(data).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			executor.MetadataTaskType:        {taskType},
			executor.MetadataCompletionToken: {token},
		})

	res, err := router.CallWithoutRetries(ctx, req)
	if err != nil {
		return err
	}
	diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, taskType, diag.CompletionRouteCompleteActor)

	if v, ok := res.GetHeaders()[executor.MetadataSaved]; ok && len(v.GetValues()) > 0 && be.durables != nil {
		durable := todo.NewDurable()
		if v.GetValues()[0] == "true" {
			durable.Settle(nil)
		} else {
			durable.Settle(errNotSavedByOwner)
		}
		be.durables.Fulfil(taskType, key, token, durable)
	}
	return nil
}

// errNotSavedByOwner settles a forwarded completion whose owner reported
// that its result was not saved.
var errNotSavedByOwner = errors.New("the daprd that owns the task did not save the result")

// cancelTask cancels the wait of this daprd for a task. Every caller cancels
// a task this daprd dispatched, and every such wait is registered in the
// pending map until it ends, except one waiting on the watch stream alone,
// which the executor actor at the key's owner cancels. With neither, the
// wait has ended, and a cancellation recorded on the executor actor could
// only reach a later attempt of the task.
func (be *ClusterTasksBackend) cancelTask(ctx context.Context, taskType, key string) error {
	pk := executor.PendingKey(taskType, key)
	if be.pending.Cancel(pk) {
		return nil
	}
	if !be.watchingOnly(pk) {
		return nil
	}

	router, err := be.actors.Router(ctx)
	if err != nil {
		return err
	}

	req := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodCancel).
		WithActor(be.executorActorType, key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{executor.MetadataTaskType: {taskType}})

	_, err = router.Call(ctx, req)

	return err
}

// OnActivityCompletion implements backend.CompletionCallbackBackend.
func (be *ClusterTasksBackend) OnActivityCompletion(req *protos.ActivityRequest, cb func(*protos.ActivityResponse, error)) func() {
	key := common.ActivityActorID(
		req.GetWorkflowInstance().GetInstanceId(),
		req.GetTaskId(),
	)

	return be.onCompletion(executor.TaskTypeActivity, key,
		func() proto.Message { return new(protos.ActivityResponse) },
		func(m proto.Message, err error) {
			if err != nil {
				cb(nil, err)
				return
			}
			cb(m.(*protos.ActivityResponse), nil)
		})
}

// OnWorkflowTaskCompletion implements backend.CompletionCallbackBackend.
func (be *ClusterTasksBackend) OnWorkflowTaskCompletion(req *protos.WorkflowRequest, cb func(*protos.WorkflowResponse, error)) func() {
	return be.onCompletion(executor.TaskTypeWorkflow, req.GetInstanceId(),
		func() proto.Message { return new(protos.WorkflowResponse) },
		func(m proto.Message, err error) {
			if err != nil {
				cb(nil, err)
				return
			}
			cb(m.(*protos.WorkflowResponse), nil)
		})
}

// onCompletionClaimTimeout bounds the registration-time placement lookup and
// parked-completion claim of onCompletion, which run without a caller context.
// On expiry the callback settles with the error and the work item is
// abandoned; the durable retry converges.
const onCompletionClaimTimeout = 30 * time.Second

// watchRewatchDelay is the pause before a waiter on the watch-stream fallback
// opens another stream after a delivery that did not settle it. The executor
// actor that served the previous stream deactivates once the stream ends. A
// stream that attaches to it before it closes gets a closed error, which the
// router retries on a fresh actor, so the pause is not needed for
// correctness: it avoids most of those retries. It also gives a settlement
// that raced the registration time to cancel the watch.
const watchRewatchDelay = 100 * time.Millisecond

func (be *ClusterTasksBackend) onCompletion(taskType, key string, newMsg func() proto.Message, cb func(proto.Message, error)) func() {
	deliver := func(res pending.Result) {
		if res.Cancelled {
			cb(nil, api.ErrTaskCancelled)
			return
		}
		m := newMsg()
		cb(m, proto.Unmarshal(res.Data, m))
	}

	// An activity waiter follows its executor key when placement moves it
	// (see follower). A workflow-turn waiter does not need to: its turn holds
	// a placement claim, so the move cancels the turn, which runs again on
	// the key's new owner.
	var f *follower
	var deregister func()
	if taskType == executor.TaskTypeActivity {
		f = be.newFollower(taskType, key, newMsg, cb)
		unregister := be.pending.RegisterMovable(executor.PendingKey(taskType, key), deliver, f.moved)
		deregister = func() {
			unregister()
			f.stop()
		}
	} else {
		deregister = be.pending.RegisterCallback(executor.PendingKey(taskType, key), deliver)
	}

	ctx, cancel := context.WithTimeout(context.Background(), onCompletionClaimTimeout)
	defer cancel()

	forced := be.forceWatchFallbackForTest()
	if forced {
		log.Warnf("TEST INJECTION: using the watch-stream fallback for %s task '%s'", taskType, key)
	} else if !be.remoteAtDispatchForTest(taskType, key) && be.executorLocal(ctx, key) {
		diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, taskType, diag.CompletionRouteWaitLocal)

		// Drain a parked stale payload WITHOUT consuming the registration:
		// the claim's payload is (at best) a superseded attempt's, and the
		// genuine completion still needs the armed callback.
		m := newMsg()
		if done, err := be.claimParked(ctx, taskType, key, m); done || err != nil {
			cb(m, err)
		}
		if f != nil {
			f.arm()
		}
		return deregister
	}

	// Non-local executor key. The registration stays: the worker that runs
	// the task is connected to this daprd and reports its result here, where
	// it is delivered without leaving the process. A result reported to
	// another daprd parks on the executor actor at the key's owner, which is
	// watched for it. An activity waiter follows the key with the follower,
	// which keeps watching until the key is local again or the wait ends,
	// so neither a broken watch stream nor a further move fails the wait. A
	// delivery that raced the registration has already invoked cb; the
	// watch just delivers again and the arbiter picks the winner. Under the
	// test injection the registration is dropped, so every result parks on
	// the executor actor.
	diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, taskType, diag.CompletionRouteWaitWatch)

	if forced {
		deregister()
		deregister = be.trackWatchOnly(executor.PendingKey(taskType, key))
	} else if f != nil {
		f.arm()
		f.moved()
		return deregister
	}

	wctx, wcancel := context.WithCancel(context.Background())
	go func() {
		defer wcancel()
		for {
			m := newMsg()
			err := be.watchCompletion(wctx, taskType, key, m)
			if wctx.Err() != nil {
				return
			}
			if errors.Is(err, errWrongTaskType) {
				log.Debugf("Watch stream for %s task '%s' served a completion of the other task type; watching again", taskType, key)
			} else {
				cb(m, err)
				if err != nil {
					return
				}
			}
			// A watch stream serves one completion. If it was a superseded
			// attempt's, durabletask discards it by completion token and
			// keeps the registration armed, so watch again: the genuine
			// completion parks on the executor actor with nothing else to
			// consume it. Settlement deregisters, which cancels wctx.
			select {
			case <-wctx.Done():
				return
			case <-time.After(watchRewatchDelay):
			}
		}
	}()
	return func() {
		deregister()
		wcancel()
	}
}

// follower keeps a local activity waiter reachable while its executor key is
// on another daprd: when the key was there at registration, or placement
// moves it off this daprd later. The waiter is registered in the pending map
// either way. Completions sent to this daprd reach it there, but completions
// sent to any other daprd are forwarded to the executor actor at the key's
// owner, where nothing waits for them. The run-activity
// reminder holds no placement claim, so the move does not cancel the activity
// either. Without the follower the activity waits until something unrelated
// ends the work item.
//
// When the executor factory reports the move, the follower watches the
// executor actor at the key's owner, as the watch-stream fallback does,
// until the key is local again or the wait ends. A stream that ends with an
// error, as when the key moves again, is opened again on the newest owner.
// The pending registration stays armed throughout, so the activity is never
// run again because of a move. A result delivered both ways is settled once
// by durabletask's arbiter.
//
// The follower acts only once onCompletion has looked the key up, and drained
// any parked payload if the key is local. A move reported before then (a
// placement dissemination can hold the lookup back) is kept and acted on at
// that point. If the lookup finds the key elsewhere, onCompletion starts the
// follower at once and opens no watch-stream fallback, so one wait never has
// two watches.
type follower struct {
	be       *ClusterTasksBackend
	taskType string
	key      string
	newMsg   func() proto.Message
	cb       func(proto.Message, error)

	ctx    context.Context
	cancel context.CancelFunc
	signal chan struct{}
	start  sync.Once

	lock       sync.Mutex
	armed      bool
	movedEarly bool
}

// followRetryMax caps the pause between watch attempts that fail, such as
// while no daprd hosts the executor actor type.
const followRetryMax = 2 * time.Second

// A follower warns once followWarnAfter watch attempts in a row have failed,
// and then at most once every followWarnEvery until one succeeds.
const (
	followWarnAfter = 5
	followWarnEvery = time.Minute
)

// watchFailures counts a follower's failed watch attempts in a row.
type watchFailures struct {
	n      int
	warned time.Time
}

// failed records a failed attempt at now and reports whether to warn.
func (w *watchFailures) failed(now time.Time) bool {
	w.n++
	if w.n < followWarnAfter || (!w.warned.IsZero() && now.Sub(w.warned) < followWarnEvery) {
		return false
	}
	w.warned = now
	return true
}

func (w *watchFailures) reset() {
	*w = watchFailures{}
}

func (be *ClusterTasksBackend) newFollower(taskType, key string, newMsg func() proto.Message, cb func(proto.Message, error)) *follower {
	ctx, cancel := context.WithCancel(context.Background())
	return &follower{
		be:       be,
		taskType: taskType,
		key:      key,
		newMsg:   newMsg,
		cb:       cb,
		ctx:      ctx,
		cancel:   cancel,
		signal:   make(chan struct{}, 1),
	}
}

// moved is called on the placement dissemination path each time the key is
// found hosted elsewhere, and by onCompletion when the key is elsewhere at
// registration, so it only signals. The goroutine starts on the first call.
func (f *follower) moved() {
	if f.ctx.Err() != nil {
		return
	}
	f.lock.Lock()
	if !f.armed {
		f.movedEarly = true
		f.lock.Unlock()
		return
	}
	f.lock.Unlock()
	f.start.Do(func() { go f.run() })
	select {
	case f.signal <- struct{}{}:
	default:
	}
}

// arm lets the follower act on moves, once onCompletion has looked the key
// up. A move reported before then is acted on now.
func (f *follower) arm() {
	f.lock.Lock()
	f.armed = true
	early := f.movedEarly
	f.lock.Unlock()
	if early {
		f.moved()
	}
}

// stop ends the follower when the wait is deregistered.
func (f *follower) stop() {
	f.cancel()
}

func (f *follower) run() {
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-f.signal:
		}
		f.watchUntilLocal()
	}
}

// watchUntilLocal watches the executor actor at the key's current owner until
// the key resolves to this daprd again or the wait ends.
func (f *follower) watchUntilLocal() {
	retry := watchRewatchDelay
	var failures watchFailures
	for {
		if f.be.executorLocal(f.ctx, f.key) || f.ctx.Err() != nil {
			return
		}
		log.Debugf("Executor key of %s task '%s' is on another daprd; watching it there for the result", f.taskType, f.key)

		m := f.newMsg()
		err := f.be.watchCompletion(f.ctx, f.taskType, f.key, m)
		if f.ctx.Err() != nil {
			return
		}
		switch {
		case err == nil, errors.Is(err, api.ErrTaskCancelled):
			// A result of a superseded attempt is discarded by its completion
			// token and the registration stays armed, so keep watching.
			f.cb(m, err)
			retry = watchRewatchDelay
			failures.reset()
		case errors.Is(err, errWrongTaskType):
			retry = watchRewatchDelay
			failures.reset()
		default:
			log.Debugf("Watch stream for %s task '%s' ended: %s; watching the key's owner again", f.taskType, f.key, err)
			if failures.failed(time.Now()) {
				log.Warnf("Workflow instance '%s' waits for the result of an activity whose executor key '%s' moved to another daprd, and %d attempts in a row to watch it there failed; retrying. Last error: %s",
					workflowOfActivityKey(f.key), f.key, failures.n, err)
			}
			retry = min(retry*2, followRetryMax)
		}

		select {
		case <-f.ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

// workflowOfActivityKey returns the workflow instance ID of an activity
// executor key (common.ActivityActorID).
func workflowOfActivityKey(key string) string {
	for range 2 {
		i := strings.LastIndex(key, common.ActivityIDSeparator)
		if i < 0 {
			break
		}
		key = key[:i]
	}
	return key
}

// claimParked drains a completion or cancellation for key that was parked on
// the co-located executor actor before the waiter registered in the pending
// map. It reports whether the wait is settled: a claimed completion is
// unmarshalled into resp, a parked cancellation surfaces as ErrTaskCancelled.
// Not-found (the steady state) leaves the waiter on its pending-map channel.
func (be *ClusterTasksBackend) claimParked(ctx context.Context, taskType, key string, resp proto.Message) (bool, error) {
	router, err := be.actors.Router(ctx)
	if err != nil {
		return false, err
	}

	req := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodClaim).
		WithActor(be.executorActorType, key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{executor.MetadataTaskType: {taskType}})

	res, err := router.Call(ctx, req)
	if err != nil {
		return false, err
	}

	switch res.GetStatus().GetCode() {
	case int32(codes.OK):
		return true, proto.Unmarshal(res.GetMessage().GetData().GetValue(), resp)
	case int32(codes.Aborted):
		return true, api.ErrTaskCancelled
	case int32(codes.NotFound):
		return false, nil
	default:
		// An unexpected status must settle the wait rather than leave the
		// waiter parked on the pending map: the work item is abandoned and
		// the durable retry converges.
		return true, fmt.Errorf("unexpected claim status %d for task %q", res.GetStatus().GetCode(), key)
	}
}

// executorLocal reports whether placement resolves the executor actor for
// key to this daprd.
func (be *ClusterTasksBackend) executorLocal(ctx context.Context, key string) bool {
	placement, err := be.actors.Placement(ctx)
	if err != nil {
		return false
	}

	lar, _, cancel, err := placement.LookupActor(ctx, &actorsapi.LookupActorRequest{
		ActorType: be.executorActorType,
		ActorID:   key,
	})
	if cancel != nil {
		cancel(nil)
	}

	return err == nil && lar.Local
}

// watchCompletion is the fallback rendezvous: a watch stream on the executor
// actor, wherever placement resolves it. The executor actor ID space is
// shared between task types, so a completion of the other type sharing this
// actor (a workflow instance ID colliding with an activity actor ID) could
// be streamed here; completions parked by current daprds carry their task
// type as a response header and are rejected on mismatch (the durable
// reminder retry converges), while completions parked by pre-upgrade daprds
// carry no header and are accepted as before.
func (be *ClusterTasksBackend) watchCompletion(ctx context.Context, taskType, key string, resp proto.Message) error {
	if d := testActivityWatchDelay(); d > 0 && taskType == executor.TaskTypeActivity {
		log.Warnf("TEST INJECTION: holding the watch stream for activity task '%s' back for %s", key, d)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	if gate := testActivityWatchGate(); gate != "" && taskType == executor.TaskTypeActivity {
		log.Warnf("TEST INJECTION: holding the watch stream for activity task '%s' back until %s exists", key, gate)
		for {
			if _, err := os.Stat(gate); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
	}

	router, err := be.actors.Router(ctx)
	if err != nil {
		return err
	}

	// Advertising the task type lets the executor actor hand a displaced
	// completion only to a watcher of its own type; the stream-side check
	// below stays as the guard for untyped deliveries. Advertising
	// acknowledgements makes the executor actor keep what it sends until
	// this watcher acknowledges it, so a stream that breaks after the send
	// does not lose the completion.
	sreq := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodWatchComplete).
		WithActor(be.executorActorType, key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			executor.MetadataTaskType:  {taskType},
			executor.MetadataWatchAcks: {"true"},
		})

	// The delivery ID of the completion received, which an executor actor
	// that keeps completions until acknowledged stamps; one from an older
	// build stamps none and expects no acknowledgement.
	var delivery string
	var cancelled bool
	err = router.CallStream(ctx, sreq, func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
		if res == nil {
			return false, errors.New("received nil response from task completion")
		}

		// The type check goes first: a cancellation carries the task type
		// it is for too, and one of the colliding other type (a workflow
		// instance ID equal to an activity actor ID) does not cancel this
		// task. One from an older build carries no type and is taken as
		// before.
		if v, ok := res.GetHeaders()[executor.MetadataTaskType]; ok && len(v.GetValues()) > 0 && v.GetValues()[0] != taskType {
			return false, fmt.Errorf("%w: received completion for task type %q while watching %q", errWrongTaskType, v.GetValues()[0], taskType)
		}

		// Received without an error: on a local call the executor actor
		// gets this return as its send's, and a failed send would leave the
		// cancellation to be handed off to a later attempt.
		if res.GetStatus().GetCode() == int32(codes.Aborted) {
			cancelled = true
			return true, nil
		}

		if taskType == executor.TaskTypeActivity && be.cutWatchResultForTest() {
			log.Warnf("TEST INJECTION: cutting the watch stream for activity task '%s' after the executor actor sent its completion", key)
			return false, errTestCutWatchResult
		}

		if uerr := proto.Unmarshal(res.GetMessage().GetData().GetValue(), resp); uerr != nil {
			return false, uerr
		}

		if v, ok := res.GetHeaders()[executor.MetadataDelivery]; ok && len(v.GetValues()) > 0 {
			delivery = v.GetValues()[0]
		}
		return true, nil
	})
	if err == nil && cancelled {
		return api.ErrTaskCancelled
	}
	if err == nil && delivery != "" {
		// The watch may end with the wait, so the acknowledgement does not
		// take its cancellation.
		go be.ackDelivery(context.WithoutCancel(ctx), taskType, key, delivery)
	}
	return err
}

// ackTimeout bounds each attempt to acknowledge a completion received on a
// watch stream. Nothing waits for an acknowledgement, so it never holds up a
// shutdown.
const ackTimeout = 10 * time.Second

// ackDelivery acknowledges a completion received on a watch stream, so its
// executor actor stops holding it. It runs after the receiver has the
// completion and does not delay it. A failed attempt is retried: until the
// acknowledgement arrives, the executor actor keeps the completion and does
// not deactivate idle. If it still fails at the end of the handoff window,
// the completion stays until a watch stream of its key takes it, where a
// duplicate is discarded, or the actor retires.
func (be *ClusterTasksBackend) ackDelivery(ctx context.Context, taskType, key, delivery string) {
	if gate := testAckGate(); gate != "" {
		log.Warnf("TEST INJECTION: holding the acknowledgement of the %s completion for '%s' back until %s exists", taskType, key, gate)
		for {
			if _, err := os.Stat(gate); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}

	// The executor actor keeps the completion until the acknowledgement
	// arrives, and its handoffs carry it for at most the handoff window, so
	// the acknowledgement is retried for that long. A call that reaches no
	// actor creates one, which records the acknowledgement, so the actor
	// being gone ends the retries too.
	wctx, cancel := context.WithTimeout(ctx, executor.HandOffWindow)
	defer cancel()

	req := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodAck).
		WithActor(be.executorActorType, key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			executor.MetadataTaskType: {taskType},
			executor.MetadataDelivery: {delivery},
		})

	unreachable := testAckUnreachable()
	if unreachable > 0 {
		log.Warnf("TEST INJECTION: the acknowledgement of the %s completion for '%s' fails for %s", taskType, key, unreachable)
	}
	start := time.Now()

	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = ackRetryInterval
	bo.MaxInterval = ackMaxRetryInterval
	bo.MaxElapsedTime = 0 // wctx bounds the attempts

	var failed bool
	err := backoff.RetryNotify(func() error {
		if time.Since(start) < unreachable {
			return errTestAckUnreachable
		}
		actx, acancel := context.WithTimeout(wctx, ackTimeout)
		defer acancel()
		router, err := be.actors.Router(actx)
		if err != nil {
			return err
		}
		_, err = router.Call(actx, req)
		return err
	}, backoff.WithContext(bo, wctx), func(err error, _ time.Duration) {
		if !failed {
			failed = true
			log.Debugf("Failed to acknowledge the %s completion for '%s' received on a watch stream: %s; retrying", taskType, key, err)
		}
	})
	switch {
	case err != nil:
		log.Warnf("Gave up acknowledging the %s completion for '%s' received on a watch stream: %s; its executor actor keeps it until the key moves", taskType, key, err)
	case failed:
		log.Debugf("Acknowledged the %s completion for '%s' received on a watch stream after retrying", taskType, key)
	}
}

// ackRetryInterval and ackMaxRetryInterval bound the pause between
// acknowledgement attempts.
const (
	ackRetryInterval    = 100 * time.Millisecond
	ackMaxRetryInterval = 2 * time.Second
)
