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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"

	actorerrors "github.com/dapr/dapr/pkg/actors/errors"
	"github.com/dapr/dapr/pkg/actors/router"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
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
// that parks a completion stamps it, every copy and handoff keeps it, and a
// watcher that acknowledges deliveries sends it back with MethodAck.
const MetadataDelivery = "delivery"

// MetadataTwin marks a completion of which a copy was forwarded to the task's
// key in the other format (see forwardSibling). Both copies carry the same
// delivery ID and keep the mark through every handoff. The executor actor
// that hands one copy to its waiter acknowledges the other on the other key,
// so that copy goes too. An acknowledgement that carries the mark is one such
// acknowledgement, and is not sent on.
const MetadataTwin = "twin"

// MetadataWatchAcks marks a WatchComplete request whose watcher acknowledges
// every completion it receives. The executor actor then keeps a completion it
// sent until the acknowledgement arrives, so a stream that breaks after the
// send does not lose it. A watcher from a build without acknowledgements does
// not send it and is served as before.
const MetadataWatchAcks = "watchacks"

// maxHandoffs is the handoff budget of a parked result, as on builds before
// the handoff window: a result with moves left of it is handed off however
// long ago it parked.
const maxHandoffs = 3

// MetadataParkedAt carries the time, in Unix milliseconds, at which a result
// first reached an executor actor. It travels with the result through every
// handoff.
const MetadataParkedAt = "parkedat"

// HandOffWindow is how long after it first parked a result keeps following
// its key, and how long a handoff keeps trying to reach the key's owner.
// During worker churn, any number of placement rounds can move a key before
// its watcher takes the result, and while no daprd hosts the executor actor
// type a handoff waits for one. Dropping a result whose waiter still waits
// leaves the workflow stuck, as nothing else settles the wait while the
// worker stays connected. Past the window, a result follows its key only
// while it has moves left of maxHandoffs, so one that nothing consumes stops
// following every retirement.
const HandOffWindow = 30 * time.Minute

func parkedAtIn(m map[string]*internalsv1pb.ListStringValue) (time.Time, bool) {
	v, ok := m[MetadataParkedAt]
	if !ok || len(v.GetValues()) == 0 {
		return time.Time{}, false
	}
	ms, err := strconv.ParseInt(v.GetValues()[0], 10, 64)
	if err != nil || ms <= 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(ms), true
}

func parkedAtValue(at time.Time) *internalsv1pb.ListStringValue {
	return &internalsv1pb.ListStringValue{Values: []string{strconv.FormatInt(at.UnixMilli(), 10)}}
}

// mayHandOff reports whether a result handed off n times so far still
// follows its key: it has moves left of maxHandoffs, or it first parked at
// the given time and is within its handoff window. A zero time means it
// carries no parked time.
func mayHandOff(at time.Time, n int, now time.Time) bool {
	return n < maxHandoffs || (!at.IsZero() && now.Sub(at) < HandOffWindow)
}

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
// The copy is the parked completion's twin: it carries the same delivery ID,
// the time the completion first parked and a handoff count, so it follows its
// key like any parked result, within the same handoff budget. Whichever copy
// a waiter takes, its actor acknowledges the other (see ackTwin).
//
// The forward runs in its own goroutine with a bounded, detached context and
// is deliberately not tracked by the actor's wait group: a slow cross-node
// call must not delay the completion reply, nor the actor's deactivation
// (Deactivate waits on the wait group, and the deactivation queue is drained
// serially). The goroutine only touches the actor's immutable identity
// fields, so it is safe past deactivation.
func (e *executor) forwardSibling(ctx context.Context, data []byte, id string, at time.Time) {
	sibling := siblingRendezvousKey(e.actorID)
	if sibling == "" {
		return
	}

	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forwardTimeout)
	go func() {
		defer cancel()
		e.callSibling(fctx, sibling, data, id, at)
	}()
}

func (e *executor) callSibling(ctx context.Context, sibling string, data []byte, id string, at time.Time) {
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
			MetadataHandoffs:  {"0"},
			MetadataTaskType:  {TaskTypeActivity},
			MetadataDelivery:  {id},
			MetadataParkedAt:  {strconv.FormatInt(at.UnixMilli(), 10)},
			MetadataTwin:      {forwardedValue},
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
	at       time.Time
}

// handOff sends what a retiring actor still held to the actor that now owns
// its key: each parked completion, then the recorded cancellations. A
// cancellation of a task type that no completion has goes at once. After a
// rebalance the owner is another host. After an idle deactivation it is this
// host, where the call creates a fresh actor, which is where the next watch
// stream attaches. Each request carries the forwarded marker, so the receiver
// does not forward it to the sibling-format key, the next handoff count, and
// the time the result first parked, so a result that nothing consumes stops
// once both its handoff window and its handoff budget are spent. A twin keeps
// its mark. A copy of a completion that the pending map already delivered,
// and a sibling copy from a build before twins, carry the marker without a
// count and never move. In a background goroutine like forwardSibling, each
// call retried until handOffUntil.
func (e *executor) handOff(ctx context.Context, parked []*internalsv1pb.InternalInvokeResponse, cancels []parkedCancel) {
	type handoff struct {
		req   *internalsv1pb.InternalInvokeRequest
		what  string
		until time.Time
	}

	// calls go one after another: they go to the same key, and the receiver
	// parks one completion at a time. apart holds cancellations of a task
	// type that no completion here has. A completion of another type that
	// waits for the receiver's slot, which can take the whole window, does
	// not hold them up, and they cannot end its wait.
	var calls, apart []handoff
	completionTypes := make(map[string]bool)
	for _, d := range parked {
		n, ok := nextHandoff(d.GetHeaders())
		if !ok {
			continue
		}
		md := map[string][]string{
			MetadataForwarded: {forwardedValue},
			MetadataHandoffs:  {strconv.Itoa(n)},
		}
		taskType := parkedTaskType(d)
		completionTypes[taskType] = true
		if taskType != "" {
			md[MetadataTaskType] = []string{taskType}
		}
		if id := deliveryOf(d.GetHeaders()); id != "" {
			md[MetadataDelivery] = []string{id}
		}
		if isTwin(d.GetHeaders()) {
			md[MetadataTwin] = []string{forwardedValue}
		}
		at, _ := parkedAtIn(d.GetHeaders())
		if !at.IsZero() {
			md[MetadataParkedAt] = []string{strconv.FormatInt(at.UnixMilli(), 10)}
		}
		calls = append(calls, handoff{
			what:  "completion",
			until: handOffUntil(at, n-1),
			req: internalsv1pb.
				NewInternalInvokeRequest(MethodComplete).
				WithActor(e.actorType, e.actorID).
				WithData(d.GetMessage().GetData().GetValue()).
				WithContentType(invokev1.ProtobufContentType).
				WithMetadata(md),
		})
	}
	for _, canc := range cancels {
		if canc.taskType == "" || !mayHandOff(canc.at, canc.handoffs, time.Now()) {
			continue
		}
		md := map[string][]string{
			MetadataForwarded: {forwardedValue},
			MetadataHandoffs:  {strconv.Itoa(canc.handoffs + 1)},
			MetadataTaskType:  {canc.taskType},
		}
		if !canc.at.IsZero() {
			md[MetadataParkedAt] = []string{strconv.FormatInt(canc.at.UnixMilli(), 10)}
		}
		c := handoff{
			what:  "cancellation",
			until: handOffUntil(canc.at, canc.handoffs),
			req: internalsv1pb.
				NewInternalInvokeRequest(MethodCancel).
				WithActor(e.actorType, e.actorID).
				WithContentType(invokev1.ProtobufContentType).
				WithMetadata(md),
		}
		// An untyped completion, from a build before the type stamp, may
		// be of either type.
		if completionTypes[canc.taskType] || completionTypes[""] {
			calls = append(calls, c)
		} else {
			apart = append(apart, c)
		}
	}
	if len(calls)+len(apart) == 0 {
		return
	}

	log.Debugf("Executor actor '%s': handing off %d parked result(s) to the owner of its key", e.actorID, len(calls)+len(apart))
	hctx := context.WithoutCancel(ctx)
	for _, cs := range [][]handoff{calls, apart} {
		if len(cs) == 0 {
			continue
		}
		go func() {
			for _, c := range cs {
				e.handOffOne(hctx, c.req, c.what, c.until)
			}
		}()
	}
}

// handOffUntil is when the handoff of a result handed off n times so far
// stops trying: the end of its handoff window, which starts when it first
// parked (a zero time when it carries none), or forwardTimeout from now while
// it has moves left of maxHandoffs, whichever is later.
func handOffUntil(at time.Time, n int) time.Time {
	var until time.Time
	if n < maxHandoffs {
		until = time.Now().Add(forwardTimeout)
	}
	if end := at.Add(HandOffWindow); !at.IsZero() && end.After(until) {
		until = end
	}
	return until
}

// handOffOne makes one handoff call, retried until until. HaltAll
// runs after the type left this host's table, but placement resolves the key
// here until the type change is disseminated, which happens only after every
// HaltAll returns. The call then fails with ErrCreatingActor, or with a closed
// target, so it is retried until the key resolves elsewhere.
//
// Each attempt is one router call without the router's own actor-not-found
// retries, so the decision to wait is made from the lookup that call makes.
// While no daprd of the app hosts the type, as when the last executor of the
// app left, that lookup has no address, and the handoff backs off until a host
// shows up: the router would retry its own lookups for seconds per attempt,
// logging each one.
func (e *executor) handOffOne(ctx context.Context, req *internalsv1pb.InternalInvokeRequest, what string, until time.Time) {
	unreachable := testHandOffUnreachable()
	if unreachable > 0 {
		log.Warnf("TEST INJECTION: the owner of executor key '%s' is unreachable for %s", e.actorID, unreachable)
	}
	if err := e.callUntil(ctx, req, until, unreachable); err != nil {
		log.Debugf("Executor actor '%s': failed to hand off a parked %s: %s", e.actorID, what, err)
		return
	}
	log.Debugf("Executor actor '%s': handed off a parked %s to the owner of its key", e.actorID, what)
}

// callUntil makes req's call to the owner of its key, retried with backoff
// while the owner cannot be reached, up to the given time. For the first
// unreachable of that time, a test injection fails every attempt.
func (e *executor) callUntil(ctx context.Context, req *internalsv1pb.InternalInvokeRequest, until time.Time, unreachable time.Duration) error {
	hctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()

	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = handOffRetryInterval
	bo.MaxInterval = handOffMaxRetryInterval
	bo.MaxElapsedTime = 0 // hctx bounds the attempts

	start := time.Now()
	return backoff.Retry(func() error {
		if time.Since(start) < unreachable {
			return errTestHandOffUnreachable
		}
		r, err := e.actors.Router(hctx)
		if err != nil {
			return backoff.Permanent(err)
		}
		if _, err = r.CallWithoutRetries(hctx, req); err != nil {
			if errors.Is(err, actorerrors.ErrCreatingActor) ||
				errors.Is(err, messages.ErrActorNoAddress) ||
				targeterrors.IsClosed(err) ||
				router.IsRetryableRemoteError(err) {
				return err
			}
			return backoff.Permanent(err)
		}
		return nil
	}, backoff.WithContext(bo, hctx))
}

// ackTwin acknowledges the completion with delivery ID id on the task's key
// in the other format, where its twin waits, so the twin goes too: its waiter
// took this copy. In the background like forwardSibling, retried within the
// handoff window. An executor of a build without twins answers with an error,
// and its copy then stays like any result nothing consumes: it follows its key
// until its handoff budget is spent. Must not block: it is called with mu held.
func (e *executor) ackTwin(id string) {
	sibling := siblingRendezvousKey(e.actorID)
	if sibling == "" || id == "" {
		return
	}
	req := internalsv1pb.
		NewInternalInvokeRequest(MethodAck).
		WithActor(e.actorType, sibling).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			MetadataDelivery: {id},
			MetadataTwin:     {forwardedValue},
		})
	go func() {
		if err := e.callUntil(context.Background(), req, time.Now().Add(HandOffWindow), 0); err != nil {
			log.Debugf("Executor actor '%s': failed to acknowledge the twin of a completion on '%s': %s", e.actorID, sibling, err)
		}
	}()
}

// isTwin reports whether a request's metadata or a parked result's headers
// carry the twin mark.
func isTwin(m map[string]*internalsv1pb.ListStringValue) bool {
	v, ok := m[MetadataTwin]
	return ok && len(v.GetValues()) > 0 && v.GetValues()[0] == forwardedValue
}

// testHandOffUnreachable is a test-only fault injection: every handoff call
// fails as if the key's owner could not be reached, until this long after the
// handoff started. Not a supported production knob.
var testHandOffUnreachable = sync.OnceValue(func() time.Duration {
	return common.EnvDurationOr("DAPR_WORKFLOW_TEST_HANDOFF_UNREACHABLE", 0)
})

var errTestHandOffUnreachable = errors.New("TEST INJECTION: the owner of the key is unreachable")

// handOffRetryInterval and handOffMaxRetryInterval bound the pause between
// handoff attempts while the key still resolves to a host that no longer
// registers the type, or to no host at all.
const (
	handOffRetryInterval    = 100 * time.Millisecond
	handOffMaxRetryInterval = time.Second
)

// nextHandoff returns the handoff count for the next move of a parked result
// with the given headers, and whether it may move at all.
func nextHandoff(headers map[string]*internalsv1pb.ListStringValue) (int, bool) {
	n, ok := handoffsIn(headers)
	if !ok && forwardedIn(headers) {
		return 0, false
	}
	at, _ := parkedAtIn(headers)
	return n + 1, mayHandOff(at, n, time.Now())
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

// deliveryOf returns the delivery ID in a request's metadata or a parked
// result's headers, or "" when there is none.
func deliveryOf(m map[string]*internalsv1pb.ListStringValue) string {
	if v, ok := m[MetadataDelivery]; ok && len(v.GetValues()) > 0 {
		return v.GetValues()[0]
	}
	return ""
}

func isForwarded(req *internalsv1pb.InternalInvokeRequest) bool {
	return forwardedIn(req.GetMetadata())
}
