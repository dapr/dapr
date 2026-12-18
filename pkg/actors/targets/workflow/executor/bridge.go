/*
Copyright 2026 The Dapr Authors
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
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/messages"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

// MetadataForwarded marks a Complete call that was already forwarded from a
// sibling-format rendezvous actor, so it is never forwarded again.
const MetadataForwarded = "forwarded"

// forwardedValue is the MetadataForwarded value of a forwarded request, and
// of the header a parked forwarded completion keeps.
const forwardedValue = "true"

// MetadataHandoffs counts how many times a parked completion or cancellation
// moved to a fresh executor actor because the actor that held it retired. A
// request that carries it also carries the forwarded marker.
const MetadataHandoffs = "handoffs"

// MetadataDelivery carries the ID of a parked completion. The executor actor
// that parks a completion stamps it, every handoff keeps it, and a watcher
// that acknowledges deliveries sends it back with MethodAck.
const MetadataDelivery = "delivery"

// MetadataWatchAcks marks a WatchComplete request whose watcher acknowledges
// every completion it receives. The executor actor then keeps a completion it
// sent until the acknowledgement arrives, so a stream that breaks after the
// send does not lose it.
const MetadataWatchAcks = "watchacks"

// MetadataWatchConfirm marks a WatchComplete request whose watcher wants the
// executor actor to confirm the watch, and that confirmation: the actor's
// first message on the stream, which carries nothing else. Until it arrives,
// the watcher cannot tell a stream that reached the key's owner from one that
// hangs on the way.
const MetadataWatchConfirm = "watchconfirm"

// MetadataKeep marks a Complete call whose caller still holds the result and
// sends it again if this call fails. The executor actor answers it only once
// a waiter took the result, or ParkTimeout passed without one; the result
// then stays parked for its waiter. If the actor retires first, it answers
// with an error, so the caller sends it to the key's new owner, and hands the
// result off there too: the copies meet by delivery ID.
const MetadataKeep = "keep"

// MetadataKeepFor carries, on a kept Complete call, how long its caller may
// still wait for an answer, in milliseconds: what is left of one ParkTimeout
// for the report, whose earlier calls may have waited already. The executor
// actor answers within that, or within ParkTimeout when it is absent.
const MetadataKeepFor = "keepfor"

// ParkTimeout is how long an executor actor holds the call of a kept
// completion that no waiter took, and how long it keeps a parked completion
// once no watcher has been on it. A waiter that is alive is registered on the
// key's owner, or watches it, or gives up once no watch stream reached it for
// the follower's timeout, which is shorter. So a completion that no watcher
// came for in that time has no waiter left, and is dropped; one that a
// watcher was on, as one whose send to it failed, stays while it may return.
//
// The worker's report waits for that answer when nothing takes its result, as
// for a result of a superseded attempt. Workers give a report 30s (the
// JavaScript and Python SDKs), and one that times out tears its work-item
// stream down, which runs all its work again, so the answer must come well
// within that.
var ParkTimeout = sync.OnceValue(func() time.Duration {
	return common.EnvDurationOr("DAPR_WORKFLOW_TEST_PARK_TIMEOUT", 20*time.Second)
})

// maxHandoffs is the handoff budget of a parked cancellation. During worker
// churn, several placement rounds can move a key before its watcher attaches.
// The budget still stops a cancellation that nothing consumes from following
// every retirement. A parked completion has no budget: it carries how long it
// has gone unwatched (MetadataUnwatched), and is dropped once that reaches
// ParkTimeout, however often it moved.
const maxHandoffs = 3

// MetadataUnwatched carries, on a handed-off completion, how long it had gone
// unwatched on the actor that handed it off, in milliseconds: no handoff
// starts its ParkTimeout again.
const MetadataUnwatched = "unwatched"

const (
	// MetadataTaskType carries the task type of a Complete/Cancel call so
	// the receiving executor actor can deliver into the correctly
	// namespaced pending entry. Calls from pre-upgrade daprds lack it; the
	// task type is then inferred from the rendezvous key shape.
	MetadataTaskType = "tasktype"

	TaskTypeActivity = "activity"
	TaskTypeWorkflow = "workflow"
)

// PendingKey namespaces a rendezvous key by task type. The executor actor ID
// space is shared between workflow tasks (bare instance ID) and activity
// tasks (the activity actor ID "<instanceID>::<taskID>"), and instance IDs
// created through the TaskHub API may themselves contain "::": a workflow
// with instance ID "abc::5" and the activity with task ID 5 of a workflow
// "abc" share the executor actor ID "abc::5". Namespacing the pending map
// keeps their waiters and completions apart; the shared executor actor
// instance is harmless as it only ferries typed deliveries.
func PendingKey(taskType, key string) string {
	return taskType + "|" + key
}

// pendingActorID returns the executor actor ID of a key made by PendingKey.
// Task types contain no "|", so the first one ends the type.
func pendingActorID(pendingKey string) (string, bool) {
	_, actorID, ok := strings.Cut(pendingKey, "|")
	return actorID, ok
}

// taskTypeOf resolves the task type of a Complete/Cancel call: from request
// metadata when present, otherwise inferred from the rendezvous key shape.
// Only pre-upgrade daprds omit the metadata, and their activity keys are
// always "<instanceID>/<taskID>" shaped, which no workflow instance ID can
// be (the scheduler rejects job names containing "/", so such a workflow
// could never have been created).
func taskTypeOf(req *internalsv1pb.InternalInvokeRequest, actorID string) string {
	if v, ok := req.GetMetadata()[MetadataTaskType]; ok && len(v.GetValues()) > 0 {
		return v.GetValues()[0]
	}
	if _, _, ok := legacyActivityKey(actorID); ok {
		return TaskTypeActivity
	}
	return TaskTypeWorkflow
}

// siblingRendezvousKey returns the rendezvous actor ID used by the other
// daprd version for the same activity task, or "" when actorID is not an
// activity rendezvous key. Pre-upgrade daprds key the activity rendezvous on
// the durabletask execution key "<instanceID>/<taskID>"; current daprds use
// the activity actor ID "<instanceID>::<taskID>::<generation>". Workflow
// rendezvous keys (the bare instance ID) are format-stable across versions
// and translate to "" unless the instance ID itself happens to end in
// "::<digits>::<digits>", in which case the spurious forward parks on an
// unwatched actor and is harmless. Instance IDs cannot contain "/" (the
// scheduler rejects such job names), so the first form only ever matches
// genuine pre-upgrade activity keys.
func siblingRendezvousKey(actorID string) string {
	if iid, taskID, ok := legacyActivityKey(actorID); ok {
		return common.ActivityActorID(iid, taskID)
	}
	i := strings.LastIndex(actorID, common.ActivityIDSeparator)
	if i <= 0 || !isTaskID(actorID[i+2:]) {
		return ""
	}
	j := strings.LastIndex(actorID[:i], common.ActivityIDSeparator)
	if j <= 0 || !isTaskID(actorID[j+2:i]) {
		return ""
	}
	return actorID[:j] + "/" + actorID[j+2:i]
}

// legacyActivityKey reports whether actorID is a pre-upgrade activity
// rendezvous key "<instanceID>/<taskID>" and returns its parts. The shape is
// unambiguous: the scheduler rejects job names containing "/", so no
// workflow instance ID (and hence no current-format rendezvous key) can
// match it.
func legacyActivityKey(actorID string) (string, int32, bool) {
	if i := strings.LastIndex(actorID, "/"); i > 0 {
		if taskID, err := strconv.ParseInt(actorID[i+1:], 10, 32); err == nil {
			return actorID[:i], int32(taskID), true
		}
	}
	return "", 0, false
}

// isTaskID reports whether s is a base-10 integer as produced by task ID
// formatting.
func isTaskID(s string) bool {
	if len(s) > 0 && s[0] == '-' {
		s = s[1:]
	}
	if len(s) == 0 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// forwardTimeout bounds a sibling forward. The forward is best effort (the
// durable reminder retry converges without it), so it must never hold
// resources for long.
const forwardTimeout = 10 * time.Second

// forwardSibling forwards a completion to the sibling-format rendezvous
// actor. It bridges rolling upgrades: a completion routed with one version's
// activity rendezvous key still reaches a waiter that rendezvouses under the
// other version's key, instead of waiting for the durable reminder retry.
// Best effort; on failure the retry path still converges.
//
// The forward runs in its own goroutine with a bounded, detached context and
// is deliberately not tracked by the actor's wait group: a slow cross-node
// call must not delay the completion reply, nor the actor's deactivation
// (Deactivate waits on the wait group, and the deactivation queue is drained
// serially). The goroutine only touches the actor's immutable identity
// fields, so it is safe past deactivation.
func (e *executor) forwardSibling(ctx context.Context, data []byte) {
	sibling := siblingRendezvousKey(e.actorID)
	if sibling == "" {
		return
	}

	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forwardTimeout)
	go func() {
		defer cancel()
		e.callSibling(fctx, sibling, data)
	}()
}

func (e *executor) callSibling(ctx context.Context, sibling string, data []byte) {
	router, err := e.actors.Router(ctx)
	if err != nil {
		log.Debugf("Executor actor '%s': unable to forward completion to sibling rendezvous '%s': %s", e.actorID, sibling, err)
		return
	}

	// Only activity keys have sibling forms, so the forward is always an
	// activity completion.
	freq := internalsv1pb.
		NewInternalInvokeRequest(MethodComplete).
		WithActor(e.actorType, sibling).
		WithData(data).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			MetadataForwarded: {forwardedValue},
			MetadataTaskType:  {TaskTypeActivity},
		})

	if _, err = router.Call(ctx, freq); err != nil {
		log.Debugf("Executor actor '%s': failed to forward completion to sibling rendezvous '%s': %s", e.actorID, sibling, err)
	}
}

// parkedCancel is a cancellation recorded on an actor that nothing served
// yet: its task type ("" when there is none) and its handoff count.
type parkedCancel struct {
	taskType string
	handoffs int
}

// handOff sends what a retiring actor still held to the actor that now owns
// its key: each parked completion, then the recorded cancellations. After a
// rebalance the owner is another host. After an idle deactivation it is this
// host, where the call creates a fresh actor, which is where the next watch
// stream attaches. Each request carries the forwarded marker, so the receiver
// does not forward it to the sibling-format key, and the next handoff count.
// A completion carries how long it had gone unwatched, so one that nothing
// consumes is dropped once that reaches ParkTimeout, and a cancellation stops
// after maxHandoffs moves. A copy of a completion that the pending map
// already delivered, and a sibling copy, carry the marker without a count and
// never move. Best effort, in a
// background goroutine like forwardSibling, with its own forwardTimeout per
// call.
func (e *executor) handOff(ctx context.Context, parked []*internalsv1pb.InternalInvokeResponse, unwatchedFor map[*internalsv1pb.InternalInvokeResponse]time.Duration, cancels []parkedCancel) {
	now := time.Now()
	var calls []handoff
	for _, d := range parked {
		n, ok := nextHandoff(d.GetHeaders())
		if !ok {
			continue
		}
		md := map[string][]string{
			MetadataForwarded: {forwardedValue},
			MetadataHandoffs:  {strconv.Itoa(n)},
		}
		if taskType := parkedTaskType(d); taskType != "" {
			md[MetadataTaskType] = []string{taskType}
		}
		if id := deliveryOf(d.GetHeaders()); id != "" {
			md[MetadataDelivery] = []string{id}
		}
		calls = append(calls, handoff{
			what:        "completion",
			unwatchedAt: now.Add(-unwatchedFor[d]),
			req: internalsv1pb.
				NewInternalInvokeRequest(MethodComplete).
				WithActor(e.actorType, e.actorID).
				WithData(d.GetMessage().GetData().GetValue()).
				WithContentType(invokev1.ProtobufContentType).
				WithMetadata(md),
		})
	}
	for _, canc := range cancels {
		if canc.taskType == "" || canc.handoffs >= maxHandoffs {
			continue
		}
		calls = append(calls, handoff{
			what: "cancellation",
			req: internalsv1pb.
				NewInternalInvokeRequest(MethodCancel).
				WithActor(e.actorType, e.actorID).
				WithContentType(invokev1.ProtobufContentType).
				WithMetadata(map[string][]string{
					MetadataForwarded: {forwardedValue},
					MetadataHandoffs:  {strconv.Itoa(canc.handoffs + 1)},
					MetadataTaskType:  {canc.taskType},
				}),
		})
	}
	if len(calls) == 0 {
		return
	}

	log.Debugf("Executor actor '%s': handing off %d parked result(s) to the owner of its key", e.actorID, len(calls))
	hctx := context.WithoutCancel(ctx)
	go func() {
		// One after another: they go to the same key, and the receiver
		// parks one completion at a time.
		for _, c := range calls {
			e.handOffOne(hctx, c)
		}
	}()
}

// handoff is one call of a retiring actor to the owner of its key.
type handoff struct {
	req  *internalsv1pb.InternalInvokeRequest
	what string
	// unwatchedAt is when a completion started to go unwatched. Each
	// attempt sends how long ago that was (MetadataUnwatched), so the time
	// spent handing it off counts too. Zero for a cancellation.
	unwatchedAt time.Time
}

// handOffOne makes one handoff call, retried until the owner of the key takes
// it. HaltAll runs after the type left this host's table, but
// placement resolves the key here until the type change is disseminated,
// which happens only after every HaltAll returns. The call then fails with
// ErrCreatingActor, or with a closed target, so it is retried until the key
// resolves elsewhere.
//
// Each attempt is one router call without the router's own actor-not-found
// retries, so the decision to wait is made from the lookup that call makes.
// While no daprd of the app hosts the type, as when the last executor of the
// app left, that lookup has no address, and the handoff backs off until a host
// shows up: the router would retry its own lookups for seconds per attempt,
// logging each one.
//
// An attempt that fails for any reason is tried again, whether the owner
// refused it, a placement round's drain cancelled it (here, or on the daprd
// that served it), or it timed out waiting for the owner's slot. Only these
// end a handoff: the owner takes the completion, the actor runtime closes (so
// Router fails), or the rule below.
//
// While no daprd of the app hosts the type, no waiter can watch for the
// result, since a daprd without the type has no worker and cancels its
// waits. A completion's handoff then stops once nobody watched it for
// ParkTimeout: the owner would drop it on arrival.
//
// A completion's handoff keeps trying until the owner answers: its waiter may
// watch the owner already, as when only this daprd cannot reach it, and
// nothing else would bring the result there. The owner drops it on arrival if
// nobody watched it for ParkTimeout, counted from before the handoff. After
// forwardTimeout it tries every handOffSlowRetryInterval only. A
// cancellation's handoff gives up after forwardTimeout.
func (e *executor) handOffOne(ctx context.Context, c handoff) {
	hctx := ctx
	if c.unwatchedAt.IsZero() {
		var cancel context.CancelFunc
		hctx, cancel = context.WithTimeout(ctx, forwardTimeout)
		defer cancel()
	}

	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = handOffRetryInterval
	bo.MaxInterval = handOffMaxRetryInterval
	bo.MaxElapsedTime = 0 // hctx bounds the attempts

	start := time.Now()
	var warned bool
	err := backoff.Retry(func() error {
		if !warned && time.Since(start) > forwardTimeout {
			warned = true
			bo.MaxInterval = handOffSlowRetryInterval
			log.Warnf("Executor actor '%s': the owner of its key has not taken a parked %s for %s; still trying", e.actorID, c.what, forwardTimeout)
		}
		if OwnerUnreachableForTest() {
			return errTestOwnerUnreachable
		}
		r, err := e.actors.Router(hctx)
		if err != nil {
			return backoff.Permanent(err)
		}
		if !c.unwatchedAt.IsZero() {
			c.req.Metadata[MetadataUnwatched] = &internalsv1pb.ListStringValue{
				Values: []string{strconv.FormatInt(time.Since(c.unwatchedAt).Milliseconds(), 10)},
			}
		}
		actx, acancel := context.WithTimeout(hctx, e.handOffAttemptFor())
		defer acancel()
		_, err = r.CallWithoutRetries(actx, c.req)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, messages.ErrActorRuntimeClosed):
			return backoff.Permanent(err)
		case errors.Is(err, messages.ErrActorNoAddress) && !c.unwatchedAt.IsZero() && time.Since(c.unwatchedAt) >= e.parkFor():
			// No daprd of the app hosts the type, so no waiter can watch
			// for it there, and the owner would drop it on arrival.
			return backoff.Permanent(err)
		default:
			return err
		}
	}, backoff.WithContext(bo, hctx))
	if err != nil {
		log.Debugf("Executor actor '%s': failed to hand off a parked %s: %s", e.actorID, c.what, err)
		return
	}
	log.Debugf("Executor actor '%s': handed off a parked %s to the owner of its key", e.actorID, c.what)
}

// OwnerUnreachableForTest reports whether, under the test-only fault
// injection DAPR_WORKFLOW_TEST_OWNER_UNREACHABLE_FILE, every call to the
// owner of an executor key that hands off or reports a result fails as if the
// owner could not be reached: while the file at that path exists. Not a
// supported production knob.
func OwnerUnreachableForTest() bool {
	path := testOwnerUnreachableFile()
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

var testOwnerUnreachableFile = sync.OnceValue(func() string {
	return os.Getenv("DAPR_WORKFLOW_TEST_OWNER_UNREACHABLE_FILE")
})

var errTestOwnerUnreachable = errors.New("TEST INJECTION: the owner of the executor key is unreachable")

// handOffRetryInterval and handOffMaxRetryInterval bound the pause between
// handoff attempts while the key still resolves to a host that no longer
// registers the type, or to no host at all.
const (
	handOffRetryInterval    = 100 * time.Millisecond
	handOffMaxRetryInterval = time.Second
	// handOffSlowRetryInterval is the pause between the attempts of a
	// completion's handoff that has failed for forwardTimeout.
	handOffSlowRetryInterval = 10 * time.Second
)

// nextHandoff returns the handoff count for the next move of a parked result
// with the given headers, and whether it may move at all.
func nextHandoff(headers map[string]*internalsv1pb.ListStringValue) (int, bool) {
	if n, ok := handoffsIn(headers); ok {
		return n + 1, true
	}
	if forwardedIn(headers) {
		return 0, false
	}
	return 1, true
}

// unwatchedIn reads how long a handed-off completion had gone unwatched from
// a request's metadata; zero when it carries none.
func unwatchedIn(m map[string]*internalsv1pb.ListStringValue) time.Duration {
	v, ok := m[MetadataUnwatched]
	if !ok || len(v.GetValues()) == 0 {
		return 0
	}
	ms, err := strconv.ParseInt(v.GetValues()[0], 10, 64)
	if err != nil || ms < 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// handoffsIn reads the handoff count of a request's metadata or a parked
// result's headers.
func handoffsIn(m map[string]*internalsv1pb.ListStringValue) (int, bool) {
	v, ok := m[MetadataHandoffs]
	if !ok || len(v.GetValues()) == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(v.GetValues()[0])
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// forwardedIn reports whether a request's metadata or a parked result's
// headers carry the forwarded marker.
func forwardedIn(m map[string]*internalsv1pb.ListStringValue) bool {
	v, ok := m[MetadataForwarded]
	return ok && len(v.GetValues()) > 0 && v.GetValues()[0] == forwardedValue
}

// deliveryOf reads the delivery ID of a request's metadata or a parked
// result's headers.
func deliveryOf(m map[string]*internalsv1pb.ListStringValue) string {
	if v, ok := m[MetadataDelivery]; ok && len(v.GetValues()) > 0 {
		return v.GetValues()[0]
	}
	return ""
}

// keepFor returns how long a kept call may wait for its answer: what its
// caller sent in MetadataKeepFor, at most parkFor.
func keepFor(req *internalsv1pb.InternalInvokeRequest, parkFor time.Duration) time.Duration {
	v, ok := req.GetMetadata()[MetadataKeepFor]
	if !ok || len(v.GetValues()) == 0 {
		return parkFor
	}
	ms, err := strconv.ParseInt(v.GetValues()[0], 10, 64)
	if err != nil || ms < 0 {
		return parkFor
	}
	return min(parkFor, time.Duration(ms)*time.Millisecond)
}

func isKept(req *internalsv1pb.InternalInvokeRequest) bool {
	v, ok := req.GetMetadata()[MetadataKeep]
	return ok && len(v.GetValues()) > 0 && v.GetValues()[0] == "true"
}

func isForwarded(req *internalsv1pb.InternalInvokeRequest) bool {
	return forwardedIn(req.GetMetadata())
}
