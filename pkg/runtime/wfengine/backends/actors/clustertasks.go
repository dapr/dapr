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
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/dapr/dapr/pkg/actors"
	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	actorerrors "github.com/dapr/dapr/pkg/actors/errors"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	"github.com/dapr/dapr/pkg/messages"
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
	// followTimeout is how long a follower keeps trying while every attempt
	// to watch its key's owner fails; see watchUntilLocal.
	followTimeout time.Duration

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
		followTimeout:     common.EnvDurationOr("DAPR_WORKFLOW_TEST_FOLLOW_TIMEOUT", defaultFollowTimeout),
	}, nil
}

func (be *ClusterTasksBackend) CompleteActivityTask(ctx context.Context, resp *protos.ActivityResponse) error {
	key := common.ActivityActorID(
		resp.GetInstanceId(),
		resp.GetTaskId(),
	)

	// Deterministic, so the result sent again hashes to the same delivery ID.
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(resp)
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
// answer was lost; see completeDurably. An attempt whose error shows that it
// delivered nothing is marked with errNotDelivered.
//
// An activity's waiter can be on a third daprd, which dispatched the activity
// and follows its key from there (see follower). The executor actor at the
// key's owner then holds the result until that waiter takes it, and this call
// keeps it too: the executor actor answers a kept completion only once a
// waiter took it, and if it retires first, the call fails and is retried at
// the key's new owner. So no result is ever only in the memory of an executor
// actor: until a waiter has it, the worker's call is not answered, and a
// worker whose call fails reports again or runs the task again. A
// workflow-turn waiter is always on the key's owner, where the result is
// delivered in-process.
func (be *ClusterTasksBackend) completeTask(ctx context.Context, taskType, key, token string, data []byte) error {
	if be.pending.Deliver(executor.PendingKey(taskType, key), data) {
		diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, taskType, diag.CompletionRouteCompleteLocal)
		return nil
	}

	if executor.OwnerUnreachableForTest() {
		return fmt.Errorf("%w: %w", errNotDelivered, errTestOwnerUnreachable)
	}

	router, err := be.actors.Router(ctx)
	if err != nil {
		return err
	}

	md := map[string][]string{
		executor.MetadataTaskType:        {taskType},
		executor.MetadataCompletionToken: {token},
	}
	if taskType == executor.TaskTypeActivity {
		md[executor.MetadataDelivery] = []string{reportDeliveryID(key, token, data)}
		// The report waits for a waiter to take its result for one
		// ParkTimeout in all, however many calls it takes: workers give a
		// report 30s. Once that is spent, the owner keeps the result for a
		// waiter that comes later, and answers at once, even while its slot
		// holds another completion.
		md[executor.MetadataKeep] = []string{strconv.FormatBool(true)}
		if left, ok := keepLeft(ctx); ok {
			md[executor.MetadataKeepFor] = []string{strconv.FormatInt(left.Milliseconds(), 10)}
		}
	}
	req := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodComplete).
		WithActor(be.executorActorType, key).
		WithData(data).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(md)

	res, err := router.CallWithoutRetries(ctx, req)
	if err != nil {
		if notDelivered(err) {
			return fmt.Errorf("%w to executor key %s: %w", errNotDelivered, key, err)
		}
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

type keepUntilKey struct{}

// withKeepUntil records in ctx when a report stops waiting for a waiter to
// take its result.
func withKeepUntil(ctx context.Context, until time.Time) context.Context {
	return context.WithValue(ctx, keepUntilKey{}, until)
}

// keepLeft returns how long a report may still wait for a waiter to take its
// result, if withKeepUntil recorded it.
func keepLeft(ctx context.Context) (time.Duration, bool) {
	until, ok := ctx.Value(keepUntilKey{}).(time.Time)
	if !ok {
		return 0, false
	}
	return max(0, time.Until(until)), true
}

// reportDeliveryID is the delivery ID of an activity result: the same for
// every report of the same result, so that the executor actor at the key's
// owner keeps one copy however often it is sent, and answers a report of one
// that a waiter took already at once.
func reportDeliveryID(key, token string, data []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(key), []byte(token), data} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(part)))
		h.Write(n[:])
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// errNotDelivered marks the error of a Complete call that delivered nothing,
// so a retry that follows it is not one that may follow a delivery whose
// answer was lost; see completeDurably.
var errNotDelivered = errors.New("completion not delivered")

// notDelivered reports whether err shows that a Complete call delivered
// nothing: it failed before it reached an executor actor, or the actor
// answered that it did not keep the completion, because it was closed or
// retired. An error that can also follow a delivery, such as a broken
// connection, is not one.
func notDelivered(err error) bool {
	if errors.Is(err, actorerrors.ErrCreatingActor) ||
		errors.Is(err, messages.ErrActorNoAddress) ||
		targeterrors.IsClosed(err) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "remote actor moved") ||
		strings.Contains(msg, "placement is disseminating") ||
		strings.Contains(msg, "failed to lookup actor") ||
		strings.Contains(msg, "actor is closed")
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
			err := be.watchCompletion(wctx, taskType, key, m, nil)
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

// defaultFollowTimeout is how long a follower keeps trying while none of
// its watch streams is confirmed by the executor actor at its key's owner,
// whether they fail, hang or wait for a placement table. It then gives up,
// and the activity runs again, on the daprd that owns its key. A confirmed
// stream may then stay quiet for as long as the activity runs. It must stay
// shorter than executor.ParkTimeout: the owner drops a result once no watcher
// has been on it for that long, and a follower that reached the owner after
// that would wait for a result that is gone.
const defaultFollowTimeout = 15 * time.Second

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
// the key resolves to this daprd again or the wait ends. If no watch stream
// is confirmed by the owner for followTimeout, the result cannot reach this
// daprd: the wait ends as cancelled, and the activity runs again.
func (f *follower) watchUntilLocal() {
	retry := watchRewatchDelay
	contact := newFollowContact(f.be.followTimeout)
	defer contact.stop()
	for {
		if f.ctx.Err() != nil {
			return
		}
		// The lookup is inside the attempt too: one that waits for a
		// placement table that does not come is no contact either.
		actx, acancel := context.WithCancel(f.ctx)
		contact.attempt(acancel)
		if f.be.executorLocal(actx, f.key) {
			acancel()
			return
		}
		log.Debugf("Executor key of %s task '%s' is on another daprd; watching it there for the result", f.taskType, f.key)

		m := f.newMsg()
		var err error
		if actx.Err() == nil {
			probed := make(chan struct{})
			go func() {
				defer close(probed)
				f.probeOldOwner(actx, contact)
			}()
			err = f.be.watchCompletion(actx, f.taskType, f.key, m, contact.confirmed)
			acancel()
			<-probed
		} else {
			err = actx.Err()
		}
		acancel()
		if f.ctx.Err() != nil {
			return
		}

		// The owner answered: its result or its cancellation counts even
		// if the timeout passed as it arrived.
		answered := err == nil || errors.Is(err, api.ErrTaskCancelled) || errors.Is(err, errWrongTaskType)
		if answered {
			contact.confirmed()
		} else if contact.lost() {
			if f.localAgain() {
				return
			}
			log.Warnf("Workflow instance '%s' waits for the result of an activity whose executor key '%s' is on another daprd, and no watch stream reached it there for %s; running the activity again. Last error: %v",
				workflowOfActivityKey(f.key), f.key, f.be.followTimeout, err)
			f.cb(f.newMsg(), api.ErrTaskCancelled)
			return
		}
		contact.ended()

		switch {
		case err == nil, errors.Is(err, api.ErrTaskCancelled):
			// A result of a superseded attempt is discarded by its completion
			// token and the registration stays armed, so keep watching.
			f.cb(m, err)
			retry = watchRewatchDelay
		case errors.Is(err, errWrongTaskType):
			retry = watchRewatchDelay
		default:
			log.Debugf("Watch stream for %s task '%s' ended: %s; watching the key's owner again", f.taskType, f.key, err)
			retry = min(retry*2, followRetryMax)
		}

		select {
		case <-f.ctx.Done():
			return
		case <-time.After(retry):
		}
	}
}

// probeOldOwner counts a watch stream as confirmed when the owner of the key
// runs a build that predates the confirmation, as during a rolling upgrade:
// such an owner never confirms, and would otherwise make the follower give up
// on a healthy stream every followTimeout. When the stream is not confirmed
// after followProbeAfter, one unary acknowledgement without a delivery goes to
// the owner. A build that predates the confirmation predates acknowledgements
// too, and answers it as an unknown method, which shows it is reachable; the
// stream is then trusted until it ends, as before. A current owner answers it
// without an error, which does not count: it confirms every stream that
// reaches it.
func (f *follower) probeOldOwner(ctx context.Context, contact *followContact) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(followProbeAfter):
	}
	if contact.isConfirmed() {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, followProbeTimeout)
	defer cancel()
	router, err := f.be.actors.Router(pctx)
	if err != nil {
		return
	}
	_, err = router.CallWithoutRetries(pctx, internalsv1pb.
		NewInternalInvokeRequest(executor.MethodAck).
		WithActor(f.be.executorActorType, f.key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{executor.MetadataTaskType: {f.taskType}}))
	if err != nil && isUnknownAck(err) && ctx.Err() == nil {
		log.Debugf("Owner of executor key '%s' predates watch confirmations; trusting its watch stream", f.key)
		contact.confirmed()
	}
}

// followProbeAfter is how long a follower waits for a watch confirmation
// before it probes for an owner that predates them, and followProbeTimeout
// bounds the probe.
const (
	followProbeAfter   = 2 * time.Second
	followProbeTimeout = 5 * time.Second
)

// isUnknownAck reports whether err is an executor actor's answer to an
// acknowledgement it does not know: it runs a build that predates them.
func isUnknownAck(err error) bool {
	return strings.Contains(err.Error(), "unknown method: "+executor.MethodAck)
}

// localAgain reports whether the key resolves to this daprd again, as when it
// moved back while a watch stream hung: the result then arrives here, and
// the follower stops rather than giving up. The lookup has its own short
// bound, so a placement that does not answer cannot hold the give-up back.
func (f *follower) localAgain() bool {
	ctx, cancel := context.WithTimeout(f.ctx, followLookupTimeout)
	defer cancel()
	return f.be.executorLocal(ctx, f.key)
}

// followLookupTimeout bounds the follower's last lookup before it gives up.
const followLookupTimeout = 5 * time.Second

// followContact tracks how long a follower has gone without a watch stream
// that the executor actor at its key's owner confirmed. The time runs from
// the start of the follow, and from the end of each confirmed stream, and
// stops while a confirmed stream is open: that stream may stay quiet for as
// long as the activity runs. When it reaches the timeout, the attempt in
// flight is cancelled, even one that hangs.
type followContact struct {
	timeout time.Duration

	lock   sync.Mutex
	since  time.Time
	inside bool
	timer  *time.Timer
	cancel context.CancelFunc
	expire bool
}

func newFollowContact(timeout time.Duration) *followContact {
	return &followContact{timeout: timeout, since: time.Now()}
}

// attempt starts the count for a new watch stream, which cancel ends.
func (c *followContact) attempt(cancel context.CancelFunc) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.inside = false
	c.expire = false
	c.cancel = cancel
	c.timer = time.AfterFunc(time.Until(c.since.Add(c.timeout)), func() {
		c.lock.Lock()
		defer c.lock.Unlock()
		if c.inside || c.cancel == nil {
			return
		}
		c.expire = true
		c.cancel()
	})
}

// isConfirmed reports whether the owner confirmed the stream in flight.
func (c *followContact) isConfirmed() bool {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.inside
}

// confirmed records that the owner confirmed the stream in flight.
func (c *followContact) confirmed() {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.inside = true
	if c.timer != nil {
		c.timer.Stop()
	}
}

// lost reports whether the attempt that just ended was cancelled because no
// stream was confirmed for the timeout.
func (c *followContact) lost() bool {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.expire
}

// ended records the end of the attempt in flight. One that was confirmed
// starts the count again.
func (c *followContact) ended() {
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.timer != nil {
		c.timer.Stop()
	}
	if c.inside {
		c.since = time.Now()
	}
	c.inside = false
	c.cancel = nil
}

func (c *followContact) stop() {
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.timer != nil {
		c.timer.Stop()
	}
	c.cancel = nil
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
// carry no header and are accepted as before. confirmed, when set, is called
// when the actor confirms the watch, which shows the stream reached it.
func (be *ClusterTasksBackend) watchCompletion(ctx context.Context, taskType, key string, resp proto.Message, confirmed func()) error {
	if d := testActivityWatchDelay(); d > 0 && taskType == executor.TaskTypeActivity {
		log.Warnf("TEST INJECTION: holding the watch stream for activity task '%s' back for %s", key, d)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
	if unreachable, hang := testActivityWatchUnreachable(); unreachable && taskType == executor.TaskTypeActivity {
		if !hang {
			return errTestWatchUnreachable
		}
		log.Warnf("TEST INJECTION: the watch stream for activity task '%s' hangs", key)
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
			if unreachable, _ = testActivityWatchUnreachable(); !unreachable {
				return errTestWatchUnreachable
			}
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
			executor.MetadataTaskType:     {taskType},
			executor.MetadataWatchAcks:    {strconv.FormatBool(true)},
			executor.MetadataWatchConfirm: {strconv.FormatBool(true)},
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
		if _, ok := res.GetHeaders()[executor.MetadataWatchConfirm]; ok {
			if confirmed != nil {
				confirmed()
			}
			return false, nil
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
// executor actor stops holding it and answers the call that reported it. It
// runs after the receiver has the completion and does not delay it. A failed
// attempt is retried for as long as the executor actor keeps a completion,
// executor.ParkTimeout. A call that reaches no actor creates one, which finds
// nothing to settle, so the actor being gone ends the retries too.
func (be *ClusterTasksBackend) ackDelivery(ctx context.Context, taskType, key, delivery string) {
	wctx, cancel := context.WithTimeout(ctx, executor.ParkTimeout())
	defer cancel()

	req := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodAck).
		WithActor(be.executorActorType, key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			executor.MetadataTaskType: {taskType},
			executor.MetadataDelivery: {delivery},
		})

	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = ackRetryInterval
	bo.MaxInterval = ackMaxRetryInterval
	bo.MaxElapsedTime = 0 // wctx bounds the attempts

	err := backoff.Retry(func() error {
		actx, acancel := context.WithTimeout(wctx, ackTimeout)
		defer acancel()
		router, err := be.actors.Router(actx)
		if err != nil {
			return err
		}
		_, err = router.Call(actx, req)
		if err != nil && isUnknownAck(err) {
			// The key's owner runs a build without acknowledgements, which
			// did not keep the completion for one either.
			return backoff.Permanent(err)
		}
		return err
	}, backoff.WithContext(bo, wctx))
	if err != nil {
		log.Debugf("Gave up acknowledging the %s completion for '%s' received on a watch stream: %s", taskType, key, err)
	}
}

// ackRetryInterval and ackMaxRetryInterval bound the pause between
// acknowledgement attempts.
const (
	ackRetryInterval    = 100 * time.Millisecond
	ackMaxRetryInterval = 2 * time.Second
)
