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
	"strconv"
	"sync/atomic"
	"time"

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

	// OnNonLocalActivity is called with the key of an activity waiter that
	// registers while the key's executor actor is on another daprd, and the
	// dispatch it registered for (see DispatchOf): a completion forwarded to
	// the key's owner cannot reach it.
	OnNonLocalActivity func(key string, dispatch any)

	// HoldNonLocalActivity, when set, is called after OnNonLocalActivity,
	// before the engine sends the activity's work item to a worker, and
	// returns once the dispatch may go out (see orphans.hold).
	HoldNonLocalActivity func(ctx context.Context, dispatch any)

	// CheckDelivery runs deliver, which hands an activity result to the
	// engine, and reports whether the engine took it. Nil takes every
	// delivery as taken.
	CheckDelivery func(key string, deliver func()) bool

	// DispatchOf, when set, returns the dispatch of an activity key that a
	// waiter registering now waits for (see orphans.dispatchOf), which its
	// pending registration carries.
	DispatchOf func(key string) any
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

	onNonLocal    func(key string, dispatch any)
	holdNonLocal  func(ctx context.Context, dispatch any)
	checkDelivery func(key string, deliver func()) bool
	dispatchOf    func(key string) any

	// forcedWatchFallbacks counts DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK
	// injections.
	forcedWatchFallbacks atomic.Int64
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
		onNonLocal:        opts.OnNonLocalActivity,
		holdNonLocal:      opts.HoldNonLocalActivity,
		checkDelivery:     opts.CheckDelivery,
		dispatchOf:        opts.DispatchOf,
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
	received := receivedOf(ctx)
	// A local waiter that discards the result, as another dispatch's of the
	// same key, is not its waiter: the dispatch it is for waits on another
	// daprd, so the result is forwarded as if no waiter were here.
	if found, accepted := be.pending.DeliverChecked(executor.PendingKey(taskType, key), data); found && accepted {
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
			executor.MetadataReceivedMs:      {strconv.FormatInt(received.UnixMilli(), 10)},
		})

	res, err := router.CallWithoutRetries(ctx, req)
	if err != nil {
		return err
	}
	diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, taskType, diag.CompletionRouteCompleteActor)

	// The key's owner had no waiter for an activity result, as when
	// placement moved the key after the dispatch, and wrote it as a report
	// row for the daprd that dispatched it (see executor.completeUnwaited).
	// The row is durable, but the workflow does not have the result yet, so
	// the answer does not carry the durable header.
	if v, ok := res.GetHeaders()[executor.MetadataReportRow]; ok && len(v.GetValues()) > 0 && v.GetValues()[0] == metadataTrue {
		route := diag.CompletionRouteReportRow
		switch {
		case firstHeader(res, executor.MetadataTokenless) == metadataTrue:
			// No completion token: pushed to the waiters attached, and
			// recorded with no result.
			route = diag.CompletionRouteReportTokenless
		case firstHeader(res, executor.MetadataRefused) == metadataTrue:
			// The row recorded a refusal: the activity runs again.
			route = diag.CompletionRouteReportRefused
		}
		diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, taskType, route)
		if be.durables != nil {
			be.durables.Fulfil(taskType, key, token, todo.NewReportRowDurable())
		}
		return nil
	}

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

// receivedKey keys the time a completion call received its result in its
// context, which every attempt of the call carries (see completeDurably): a
// retry does not move the time of the result's report forward.
type receivedKey struct{}

func withReceived(ctx context.Context, received time.Time) context.Context {
	return context.WithValue(ctx, receivedKey{}, received)
}

func receivedOf(ctx context.Context) time.Time {
	if received, ok := ctx.Value(receivedKey{}).(time.Time); ok {
		return received
	}
	return time.Now()
}

// errNotSavedByOwner settles a forwarded completion whose owner reported
// that its result was not saved.
var errNotSavedByOwner = errors.New("the daprd that owns the task did not save the result")

func (be *ClusterTasksBackend) cancelTask(ctx context.Context, taskType, key string) error {
	if be.pending.Cancel(executor.PendingKey(taskType, key)) {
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
	deliver := func(res pending.Result) bool {
		if res.Cancelled {
			cb(nil, api.ErrTaskCancelled)
			return true
		}
		m := newMsg()
		if err := proto.Unmarshal(res.Data, m); err != nil {
			cb(m, err)
			return true
		}
		if taskType != executor.TaskTypeActivity || be.checkDelivery == nil {
			cb(m, nil)
			return true
		}
		return be.checkDelivery(key, func() { cb(m, nil) })
	}

	var dispatch any
	if taskType == executor.TaskTypeActivity && be.dispatchOf != nil {
		dispatch = be.dispatchOf(key)
	}
	deregister := be.pending.RegisterDispatchCallback(executor.PendingKey(taskType, key), dispatch, deliver)

	ctx, cancel := context.WithTimeout(context.Background(), onCompletionClaimTimeout)
	defer cancel()

	if taskType == executor.TaskTypeActivity && !testLegacyActivityWaiters() {
		return be.onActivityCompletion(ctx, key, dispatch, deregister)
	}

	if be.forceWatchFallbackForTest() {
		log.Warnf("TEST INJECTION: using the watch-stream fallback for %s task '%s'", taskType, key)
	} else if be.executorLocal(ctx, key) {
		diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, taskType, diag.CompletionRouteWaitLocal)

		// Drain a parked stale payload WITHOUT consuming the registration:
		// the claim's payload is (at best) a superseded attempt's, and the
		// genuine completion still needs the armed callback.
		m := newMsg()
		if done, err := be.claimParked(ctx, taskType, key, m); done || err != nil {
			cb(m, err)
		}
		return deregister
	}

	// Non-local executor: the pending registration cannot be fed, so replace
	// it with the watch stream. A delivery that raced the registration has
	// already invoked cb; the watch just delivers again and the arbiter
	// picks the winner.
	deregister()

	diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, taskType, diag.CompletionRouteWaitWatch)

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
	return wcancel
}

// onActivityCompletion finishes the registration of an activity waiter. The
// waiter stays in the pending map whether or not its key's executor actor is
// on this daprd: a result reported here reaches it directly. When the
// executor actor is elsewhere, a result reported to another daprd and
// forwarded to it finds no waiter there, and is written as a report row,
// which the waiter reads (orphans.go). There is no watch stream for the
// result.
func (be *ClusterTasksBackend) onActivityCompletion(ctx context.Context, key string, dispatch any, deregister func()) func() {
	if !be.executorLocal(ctx, key) {
		if be.onNonLocal != nil {
			be.onNonLocal(key, dispatch)
		}
		if be.holdNonLocal != nil {
			be.holdNonLocal(ctx, dispatch)
		}
		return deregister
	}

	// Nothing is claimed from the executor actor here: the engine registers
	// before it sends the work item, so what is parked there is another
	// dispatch's, a copy kept for the watch stream of a daprd that predates
	// report rows.
	diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, executor.TaskTypeActivity, diag.CompletionRouteWaitLocal)
	return deregister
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

	router, err := be.actors.Router(ctx)
	if err != nil {
		return err
	}

	// Advertising the task type lets the executor actor hand a displaced
	// completion only to a watcher of its own type; the stream-side check
	// below stays as the guard for untyped deliveries.
	sreq := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodWatchComplete).
		WithActor(be.executorActorType, key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{executor.MetadataTaskType: {taskType}})

	return router.CallStream(ctx, sreq, func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
		if res == nil {
			return false, errors.New("received nil response from task completion")
		}

		if res.GetStatus().GetCode() == int32(codes.Aborted) {
			return false, api.ErrTaskCancelled
		}

		if v, ok := res.GetHeaders()[executor.MetadataTaskType]; ok && len(v.GetValues()) > 0 && v.GetValues()[0] != taskType {
			return false, fmt.Errorf("%w: received completion for task type %q while watching %q", errWrongTaskType, v.GetValues()[0], taskType)
		}

		if err := proto.Unmarshal(res.GetMessage().GetData().GetValue(), resp); err != nil {
			return false, err
		}

		return true, nil
	})
}
