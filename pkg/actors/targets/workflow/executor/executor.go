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

package executor

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/lock"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.actors.targets.executor")

const (
	MethodComplete      = "Complete"
	MethodCancel        = "Cancel"
	MethodClaim         = "Claim"
	MethodWatchComplete = "WatchComplete"
	MethodAck           = "Ack"
)

type executor struct {
	*factory
	actorID string
	lock    *lock.Lock

	closeCh    chan struct{}
	completeCh chan *internalsv1pb.InternalInvokeResponse
	// cancelCh is closed and replaced, under mu, each time a cancellation
	// is recorded, waking the watch streams and blocked completers to check
	// whether it is for their task type.
	cancelCh chan struct{}

	watchLock chan struct{}

	// displaced holds a parked completion of the colliding other task type
	// that a claim drained from completeCh. It cannot be put back on the
	// channel: a completer blocked on a full channel (the only sender
	// outside mu) can refill the freed slot first, and the non-blocking
	// put-back would silently drop the payload. Guarded by mu; consumed by
	// the first matching claim or watch stream. While it is non-nil the
	// actor must not deactivate, or the payload would be stranded.
	displaced *internalsv1pb.InternalInvokeResponse

	// held holds completions that a watch stream took and that are not
	// settled yet: sent to a watcher that acknowledges deliveries and not
	// acknowledged yet, or put back after a send that failed. The next watch
	// stream or claim of their type is served them first. Guarded by mu.
	// While it is non-empty the actor must not deactivate idle, or each
	// deactivation would spend a handoff on them.
	held []*internalsv1pb.InternalInvokeResponse

	// mu serializes each side's check-then-act pair of the rendezvous:
	// complete's pending-map miss followed by its channel park, cancel's map
	// miss followed by closing cancelCh, claim's drain of both, and close on
	// deactivation. Without it a waiter's whole Register+Claim can land
	// between a completer's miss and its park, with each side missing the
	// other. Every section held under it is non-blocking.
	mu sync.Mutex

	// slotFreed is closed and replaced, under mu, after every receive that
	// frees the completeCh slot. A completer that found the channel full
	// waits on it and then repeats its check and park under mu.
	slotFreed chan struct{}

	closed atomic.Bool
	// cancels holds the cancellations recorded on this actor, by task type.
	// The actor ID space is shared by the two task types (a workflow
	// instance ID can equal an activity actor ID), so a cancellation is
	// served only to a claim or watch stream of its own type. Guarded by
	// mu.
	cancels map[string]*cancelRecord
	wg      sync.WaitGroup
}

// cancelRecord is a cancellation recorded on an actor.
type cancelRecord struct {
	// served is set once a claim or watch stream was answered with it. It
	// keeps answering later claims and watch streams of its type on this
	// actor, but a retiring actor does not hand it off: it must not reach a
	// later attempt's waiter.
	served bool
	// handoffs is its handoff count, and movable whether a retiring actor
	// may hand it off at all: not when it arrived by a forward that carries
	// no count. at is when it was first recorded on any actor.
	handoffs int
	movable  bool
	at       time.Time
}

// parkedAtOr returns the parked time a handed-off result carries, or now.
func parkedAtOr(m map[string]*internalsv1pb.ListStringValue, now time.Time) time.Time {
	if at, ok := parkedAtIn(m); ok {
		return at
	}
	return now
}

func (e *executor) InvokeMethod(ctx context.Context, req *internalsv1pb.InternalInvokeRequest) (res *internalsv1pb.InternalInvokeResponse, err error) {
	if err = e.enter(); err != nil {
		if req.GetMessage().GetMethod() == MethodClaim {
			return &internalsv1pb.InternalInvokeResponse{
				Status: &internalsv1pb.Status{Code: int32(codes.NotFound)},
			}, nil
		}
		return nil, err
	}

	var run func()
	// A completion delivered here is answered once its result is saved.
	var durably bool

	defer func() {
		switch {
		case run == nil:
		case durably:
			res, err = e.deliverDurably(ctx, req, run)
		default:
			run()
		}
	}()
	defer e.wg.Done()

	switch req.GetMessage().GetMethod() {
	case MethodComplete:
		run, err = e.complete(ctx, req)
		durably = true
	case MethodCancel:
		run, err = e.cancel(req)
	case MethodClaim:
		res = e.claim(req)
	case MethodAck:
		e.ack(req)
	default:
		err = errors.New("unknown method: " + req.GetMessage().GetMethod())
	}

	return res, err
}

func (e *executor) complete(ctx context.Context, req *internalsv1pb.InternalInvokeRequest) (func(), error) {
	taskType := taskTypeOf(req, e.actorID)

	// The task type header lets a watcher of the colliding other task type
	// (a workflow instance ID equal to an activity actor ID) reject a
	// completion that is not for it; pre-upgrade watchers ignore it.
	d := &internalsv1pb.InternalInvokeResponse{
		Status: &internalsv1pb.Status{
			Code: int32(codes.OK),
		},
		Headers: map[string]*internalsv1pb.ListStringValue{
			MetadataTaskType: {Values: []string{taskType}},
		},
		Message: &commonv1pb.InvokeResponse{
			Data: req.GetMessage().GetData(),
		},
	}
	// A forwarded completion keeps its marker and its handoff count while
	// parked, so a retiring actor knows whether it may move it again.
	if isForwarded(req) {
		d.Headers[MetadataForwarded] = &internalsv1pb.ListStringValue{Values: []string{forwardedValue}}
	}
	if n, counted := handoffsIn(req.GetMetadata()); counted {
		d.Headers[MetadataHandoffs] = &internalsv1pb.ListStringValue{Values: []string{strconv.Itoa(n)}}
	}
	if isTwin(req.GetMetadata()) {
		d.Headers[MetadataTwin] = &internalsv1pb.ListStringValue{Values: []string{forwardedValue}}
	}
	// A handed-off completion, and a twin, keep the delivery ID they were
	// sent under, so an acknowledgement that reaches this actor still matches.
	id := deliveryOf(req.GetMetadata())
	handedOff := id != ""
	if !handedOff {
		id = uuid.NewString()
	}
	d.Headers[MetadataDelivery] = &internalsv1pb.ListStringValue{Values: []string{id}}
	at := parkedAtOr(req.GetMetadata(), time.Now())
	d.Headers[MetadataParkedAt] = parkedAtValue(at)
	data := req.GetMessage().GetData().GetValue()

	// The waiter for this task normally lives on this host (it shares this
	// actor's ID, so placement co-locates them) and is registered in the
	// process-local pending map: deliver in-process. A callback waiter's
	// continuation is handed back as run and executed by InvokeMethod on
	// this goroutine once every lock is released. The channel park below
	// remains for waiters that fell back to a WatchComplete stream and for
	// waiters whose Register+Claim has not happened yet. The miss and the
	// park are one critical section: a claim can never observe the channel
	// empty after the map was checked but before the park lands.
	e.mu.Lock()
	if handedOff && e.receivedLocked(d) {
		idle := e.emptyLocked()
		e.mu.Unlock()
		if idle {
			e.tryDeactivate()
		}
		return nil, nil
	}
	if run, deactivate, ok := e.deliverLocked(taskType, d, data); ok {
		e.mu.Unlock()
		if deactivate {
			e.tryDeactivate()
		}
		return run, nil
	}

	// A concurrent claim may have found nothing and requested deactivation;
	// the close happens under mu, so this check is race-free: parking into a
	// closed actor would strand the payload, erroring instead makes the
	// caller's closed-actor retry redeliver onto a fresh actor.
	if e.closedLocked() {
		e.mu.Unlock()
		return nil, targeterrors.NewClosed("executor")
	}

	// No waiter is registered on this host. If no watch stream is parked on
	// this actor either, and this call was not itself forwarded, a parked
	// completion is forwarded once to the sibling-format rendezvous actor as
	// its twin: during a rolling upgrade the waiter may rendezvous under the
	// other version's activity key. Only activity keys have sibling forms, so
	// workflow completions never forward (a workflow instance ID that happens
	// to look like an activity key must not be rewritten).
	forward := taskType == TaskTypeActivity && !isForwarded(req) && siblingRendezvousKey(e.actorID) != ""
	twin := forward && len(e.watchLock) == 0
	if e.parkTwinLocked(d, twin) {
		e.mu.Unlock()
		if twin {
			e.forwardSibling(ctx, data, id, at)
		}
		return nil, nil
	}
	freed := e.slotFreed
	e.mu.Unlock()

	// The channel already holds an earlier parked completion (a superseded
	// attempt). Wait until a receive frees the slot, then repeat the
	// pending-map check and the park under mu. Every park then follows a
	// map miss in the same critical section: a waiter that registered in
	// the meantime gets the payload directly, and nothing can park after a
	// retirement drained the actor under mu.
	// A cancellation of this task type, recorded before the wait or while it
	// waits, ends it: cancelCh is replaced on every recorded cancellation,
	// so the recorded ones are read under mu each time round.
	for {
		e.mu.Lock()
		if e.cancels[taskType] != nil {
			e.mu.Unlock()
			return nil, errCanceledBeforeSent
		}
		cancelled := e.cancelCh
		e.mu.Unlock()

		select {
		case <-freed:
		case <-cancelled:
			continue
		case <-e.closeCh:
			return nil, targeterrors.NewClosed("executor")
		case <-ctx.Done():
			return nil, errors.New("context cancelled before completion result was sent")
		}

		e.mu.Lock()
		if e.cancels[taskType] != nil {
			e.mu.Unlock()
			return nil, errCanceledBeforeSent
		}
		if handedOff && e.receivedLocked(d) {
			idle := e.emptyLocked()
			e.mu.Unlock()
			if idle {
				e.tryDeactivate()
			}
			return nil, nil
		}
		if run, deactivate, ok := e.deliverLocked(taskType, d, data); ok {
			e.mu.Unlock()
			if deactivate {
				e.tryDeactivate()
			}
			return run, nil
		}
		if e.closedLocked() {
			e.mu.Unlock()
			return nil, targeterrors.NewClosed("executor")
		}
		twin := forward && len(e.watchLock) == 0
		if e.parkTwinLocked(d, twin) {
			e.mu.Unlock()
			if twin {
				e.forwardSibling(ctx, data, id, at)
			}
			return nil, nil
		}
		freed = e.slotFreed
		e.mu.Unlock()
	}
}

// deliverLocked hands data to a waiter registered in the pending map, and
// reports whether it did and whether the actor may deactivate. A stale watch
// stream from a superseded attempt may still be parked on this actor, so a
// delivery also parks a copy that it can take and end on; the workflow-side
// dedup guards discard the duplicate. The copy carries the forwarded marker
// without a handoff count, so a retiring actor never hands it to another
// waiter. A twin delivered here acknowledges its other copy, and the copy
// parked for a stale watch stream is no longer marked. Must be called with mu
// held.
func (e *executor) deliverLocked(taskType string, d *internalsv1pb.InternalInvokeResponse, data []byte) (func(), bool, bool) {
	if e.pending == nil {
		return nil, false, false
	}
	run, delivered := e.pending.DeliverDeferred(PendingKey(taskType, e.actorID), data)
	if !delivered {
		return nil, false, false
	}

	if isTwin(d.GetHeaders()) {
		e.ackTwin(deliveryOf(d.GetHeaders()))
		delete(d.GetHeaders(), MetadataTwin)
	}
	delete(d.GetHeaders(), MetadataHandoffs)
	d.Headers[MetadataForwarded] = &internalsv1pb.ListStringValue{Values: []string{forwardedValue}}
	e.parkLocked(d)
	return run, e.displaced == nil, true
}

// parkLocked parks d if the completeCh slot is free. Must be called with mu
// held: parks happen only under mu.
func (e *executor) parkLocked(d *internalsv1pb.InternalInvokeResponse) bool {
	select {
	case e.completeCh <- d:
		return true
	default:
		return false
	}
}

// parkTwinLocked parks d as parkLocked does, marked as a twin when twin is
// set. The mark is set before the park: a watch stream takes a parked
// completion without mu. Must be called with mu held.
func (e *executor) parkTwinLocked(d *internalsv1pb.InternalInvokeResponse, twin bool) bool {
	if twin {
		d.Headers[MetadataTwin] = &internalsv1pb.ListStringValue{Values: []string{forwardedValue}}
	}
	if e.parkLocked(d) {
		return true
	}
	if twin {
		delete(d.GetHeaders(), MetadataTwin)
	}
	return false
}

// slotFreedLocked wakes the completers that wait for a free completeCh slot.
// Must be called with mu held, after a receive from completeCh.
func (e *executor) slotFreedLocked() {
	close(e.slotFreed)
	e.slotFreed = make(chan struct{})
}

// closedLocked reports whether the actor has closed. Must be called with mu
// held, where the close also happens.
func (e *executor) closedLocked() bool {
	select {
	case <-e.closeCh:
		return true
	default:
		return false
	}
}

// claim hands a parked completion to a co-located waiter whose pending-map
// registration lost the race with the completion RPC: complete() found no
// waiter and parked the payload in completeCh, which the pending map never
// consults. The waiter registers first and claims second; complete()'s
// map-miss and park form one mu critical section and this whole drain is
// another, so the two sides cannot interleave: a completer that missed the
// map has parked before any later claim runs, and a claim that found nothing
// ran before the completer's map check, which then finds the registered
// waiter. Non-blocking: no parked completion means the waiter goes back to
// its pending-map channel, where any later completion is delivered directly.
func (e *executor) claim(req *internalsv1pb.InternalInvokeRequest) *internalsv1pb.InternalInvokeResponse {
	claimType := taskTypeOf(req, e.actorID)

	e.mu.Lock()
	defer e.mu.Unlock()

	// A completion a watch stream took but did not settle is older than
	// anything displaced or still in the channel.
	if d := e.takeHeldLocked(func(d *internalsv1pb.InternalInvokeResponse) bool {
		pt := parkedTaskType(d)
		return pt == "" || pt == claimType
	}); d != nil {
		return e.claimed(d)
	}

	// A completion of this type displaced by an earlier claim of the
	// colliding other task type is checked first: it is older than anything
	// still in the channel.
	if d := e.displaced; d != nil && parkedTaskType(d) == claimType {
		e.displaced = nil
		return e.claimed(d)
	}

	// Drain parked completions. One of the colliding other task type (a
	// workflow instance ID equal to an activity actor ID) belongs to a
	// different waiter and is moved to the displaced slot rather than put
	// back: a waiting completer can take the slot the drain freed. A
	// same-type duplicate overwrites the slot, which the workflow-side dedup
	// guards make safe.
	for {
		var d *internalsv1pb.InternalInvokeResponse
		select {
		case d = <-e.completeCh:
			e.slotFreedLocked()
		default:
		}
		if d == nil {
			break
		}
		if pt := parkedTaskType(d); pt != "" && pt != claimType {
			e.displaced = d
			continue
		}
		return e.claimed(d)
	}

	if c := e.cancels[claimType]; c != nil {
		// Served: a retiring actor must not hand it to a later attempt's
		// waiter. It still answers later claims of its type on this actor.
		c.served = true
		if e.idleLocked() {
			e.tryDeactivate()
		}
		return abortedResponse(claimType)
	}

	// Nothing parked for this type: the waiter rendezvouses through the
	// pending map, which completions arriving on this daprd reach without
	// touching this actor, so don't leave an idle entry in the table (a
	// later remote forward simply re-creates it), unless a displaced
	// completion still needs the actor alive for its own waiter. A
	// completion racing this deactivation either finds the still-registered
	// waiter in the map, or observes the closed actor (the close and
	// complete's closed-check are both under mu) and is redelivered by the
	// caller's retry onto a fresh actor. A park can only slip in before the
	// close after the waiter deregistered, where the durable reminder retry
	// already owns redelivery.
	if e.idleLocked() {
		e.tryDeactivate()
	}
	return &internalsv1pb.InternalInvokeResponse{
		Status: &internalsv1pb.Status{Code: int32(codes.NotFound)},
	}
}

// claimed finalizes a successful claim under mu: a stale watch stream from a
// superseded attempt is fed a copy so it terminates promptly (duplicates are
// discarded by the workflow-side dedup guards), and the actor deactivates
// when no watcher is parked and nothing displaced remains for the colliding
// other task type. A claimed twin acknowledges its other copy. d itself is
// not changed: a claim can take a held completion that a watch stream is
// still sending.
func (e *executor) claimed(d *internalsv1pb.InternalInvokeResponse) *internalsv1pb.InternalInvokeResponse {
	if isTwin(d.GetHeaders()) {
		e.ackTwin(deliveryOf(d.GetHeaders()))
	}
	if len(e.watchLock) > 0 {
		e.parkLocked(withoutTwin(d))
	} else if e.idleLocked() {
		e.tryDeactivate()
	}
	return d
}

// withoutTwin returns d without the twin mark: d itself when it has none,
// otherwise a new response that shares d's status and message, so d, which
// may be in flight, is not changed.
func withoutTwin(d *internalsv1pb.InternalInvokeResponse) *internalsv1pb.InternalInvokeResponse {
	if !isTwin(d.GetHeaders()) {
		return d
	}
	headers := make(map[string]*internalsv1pb.ListStringValue, len(d.GetHeaders()))
	for k, v := range d.GetHeaders() {
		if k != MetadataTwin {
			headers[k] = v
		}
	}
	return &internalsv1pb.InternalInvokeResponse{
		Status:   d.GetStatus(),
		Headers:  headers,
		Trailers: d.GetTrailers(),
		Message:  d.GetMessage(),
	}
}

// emptyLocked reports whether the actor holds nothing and no watch stream is
// parked on it. Must be called with mu held.
func (e *executor) emptyLocked() bool {
	return e.idleLocked() && len(e.completeCh) == 0 && len(e.watchLock) == 0
}

// idleLocked reports whether the actor holds nothing that its idle
// deactivation would have to hand off: no displaced completion and no held
// one. Must be called with mu held.
func (e *executor) idleLocked() bool {
	return e.displaced == nil && len(e.held) == 0
}

// takeHeldLocked removes and returns the oldest held completion that match
// accepts, or nil. Must be called with mu held.
func (e *executor) takeHeldLocked(match func(*internalsv1pb.InternalInvokeResponse) bool) *internalsv1pb.InternalInvokeResponse {
	for i, d := range e.held {
		if match(d) {
			e.held = append(e.held[:i:i], e.held[i+1:]...)
			return d
		}
	}
	return nil
}

// holdLocked keeps d among the held completions, unless one with its
// delivery ID is held already. Must be called with mu held.
func (e *executor) holdLocked(d *internalsv1pb.InternalInvokeResponse) {
	if id := deliveryOf(d.GetHeaders()); id != "" {
		for _, h := range e.held {
			if deliveryOf(h.GetHeaders()) == id {
				return
			}
		}
	}
	e.held = append(e.held, d)
}

// send streams one completion to a watcher. A completion sent to a watcher
// that acknowledges deliveries is held until the acknowledgement arrives, and
// is held before the send so an acknowledgement racing it finds it. One whose
// send failed is held for the next watch stream or claim. Either way a stream
// that breaks does not lose it: a watcher whose stream broke watches again
// and is served it first, and a retiring actor hands it off. A twin that a
// watcher without acknowledgements received acknowledges its other copy.
func (e *executor) send(stream func(*internalsv1pb.InternalInvokeResponse) (bool, error), d *internalsv1pb.InternalInvokeResponse, acks bool) error {
	keep := acks && deliveryOf(d.GetHeaders()) != ""
	if keep {
		e.mu.Lock()
		e.holdLocked(d)
		e.mu.Unlock()
	}
	_, err := stream(d)
	switch {
	case keep:
	case err != nil:
		e.mu.Lock()
		e.holdLocked(d)
		e.mu.Unlock()
	case isTwin(d.GetHeaders()):
		e.ackTwin(deliveryOf(d.GetHeaders()))
	}
	return err
}

// sendCancel answers a watch stream with a cancellation of taskType. Once the
// send succeeded it is served, and a retiring actor no longer hands it off,
// so it cannot reach a later attempt's waiter. A failed send leaves it as it
// is: served if a claim took it while the send was under way, otherwise kept
// for the next watch stream or claim. A retirement reads it only after this
// stream returned.
func (e *executor) sendCancel(stream func(*internalsv1pb.InternalInvokeResponse) (bool, error), taskType string, c *cancelRecord) error {
	if _, err := stream(abortedResponse(taskType)); err != nil {
		return err
	}
	e.mu.Lock()
	c.served = true
	e.mu.Unlock()
	return nil
}

// ack settles a completion its watcher received: every copy of it on this
// actor goes. A copy is held here if this actor sent it, and parked or
// displaced if the actor that sent it retired and handed it to this one,
// the key's new owner, where the acknowledgement goes too. The handed-off
// copy can also arrive after the acknowledgement: an ack that finds no copy
// is remembered on this host, and the copy is dropped when it arrives. Both
// happen under mu, where a handed-off copy is checked before it is delivered
// or parked, so a copy that arrives during the ack cannot slip past it. A
// settled twin acknowledges its other copy, unless this acknowledgement came
// from there: the waiter took that one.
func (e *executor) ack(req *internalsv1pb.InternalInvokeRequest) {
	id := deliveryOf(req.GetMetadata())
	if id == "" {
		return
	}
	fromTwin := isTwin(req.GetMetadata())
	e.mu.Lock()
	settled, twin := e.settleLocked(id)
	switch {
	case !settled:
		e.acked.add(id, time.Now(), fromTwin)
	case twin && !fromTwin:
		e.ackTwin(id)
	}
	idle := e.emptyLocked()
	e.mu.Unlock()
	if idle {
		e.tryDeactivate()
	}
}

// receivedLocked reports whether the handed-off completion d was
// acknowledged on this host: its watcher received it, or its waiter took its
// twin, and d is dropped. A twin dropped for its own watcher's
// acknowledgement acknowledges its other copy. Must be called with mu held,
// where ack records it.
func (e *executor) receivedLocked(d *internalsv1pb.InternalInvokeResponse) bool {
	id := deliveryOf(d.GetHeaders())
	acked, fromTwin := e.acked.has(id, time.Now())
	if acked && !fromTwin && isTwin(d.GetHeaders()) {
		e.ackTwin(id)
	}
	return acked
}

// settleLocked removes every copy of the completion with delivery ID id that
// the actor holds, held, displaced or parked, and reports whether there was
// one, and whether one was a twin. Must be called with mu held.
func (e *executor) settleLocked(id string) (settled, twin bool) {
	for {
		d := e.takeHeldLocked(func(d *internalsv1pb.InternalInvokeResponse) bool {
			return deliveryOf(d.GetHeaders()) == id
		})
		if d == nil {
			break
		}
		settled = true
		twin = twin || isTwin(d.GetHeaders())
	}
	if e.displaced != nil && deliveryOf(e.displaced.GetHeaders()) == id {
		twin = twin || isTwin(e.displaced.GetHeaders())
		e.displaced = nil
		settled = true
	}
	// Every park happens under mu, so a parked completion of another
	// delivery can be put back.
	select {
	case d := <-e.completeCh:
		if deliveryOf(d.GetHeaders()) == id {
			e.slotFreedLocked()
			twin = twin || isTwin(d.GetHeaders())
			settled = true
		} else {
			e.completeCh <- d
		}
	default:
	}
	return settled, twin
}

// parkedTaskType reads the task type a parked completion was stamped with by
// complete; "" only for payloads parked by builds predating the stamp, which
// any claimer may take.
func parkedTaskType(d *internalsv1pb.InternalInvokeResponse) string {
	if v, ok := d.GetHeaders()[MetadataTaskType]; ok && len(v.GetValues()) > 0 {
		return v.GetValues()[0]
	}
	return ""
}

func (e *executor) cancel(req *internalsv1pb.InternalInvokeRequest) (func(), error) {
	e.mu.Lock()
	var run func()
	var cancelled bool
	if e.pending != nil {
		run, cancelled = e.pending.CancelDeferred(PendingKey(taskTypeOf(req, e.actorID), e.actorID))
	}
	if cancelled {
		deactivate := e.idleLocked()
		e.mu.Unlock()
		if deactivate {
			e.tryDeactivate()
		}
		return run, nil
	}

	// A retirement took its snapshot of the recorded cancellation under mu
	// when it closed the actor, so a cancellation recorded after the close
	// would be dropped. As in complete(), a closed actor errors instead, and
	// the caller's closed-actor retry records it on a fresh actor.
	if e.closedLocked() {
		e.mu.Unlock()
		return nil, targeterrors.NewClosed("executor")
	}

	// Cancels are at-least-once (stream disconnect cleanup and executor
	// shutdown can both cancel the same task); only the first of a task
	// type is recorded. The miss and the record are one mu critical
	// section, mirroring complete's miss-then-park, so a claim can never run
	// between them. A retiring actor may hand it off, unless it arrived by a
	// forward that carries no handoff count (it never moves again).
	taskType := taskTypeOf(req, e.actorID)
	if e.cancels[taskType] == nil {
		c := &cancelRecord{movable: !isForwarded(req), at: parkedAtOr(req.GetMetadata(), time.Now())}
		if n, ok := handoffsIn(req.GetMetadata()); ok {
			c.handoffs, c.movable = n, true
		}
		if e.cancels == nil {
			e.cancels = make(map[string]*cancelRecord)
		}
		e.cancels[taskType] = c
		close(e.cancelCh)
		e.cancelCh = make(chan struct{})
	}
	e.mu.Unlock()
	return nil, nil
}

var errCanceledBeforeSent = errors.New("canceled before completion result was sent")

// abortedResponse answers a claim or watch stream with a cancellation of
// taskType. The task type header lets the watcher check that it is for it.
func abortedResponse(taskType string) *internalsv1pb.InternalInvokeResponse {
	return &internalsv1pb.InternalInvokeResponse{
		Status: &internalsv1pb.Status{Code: int32(codes.Aborted)},
		Headers: map[string]*internalsv1pb.ListStringValue{
			MetadataTaskType: {Values: []string{taskType}},
		},
	}
}

// cancelForLocked returns the unserved or served cancellation that answers a
// watch stream of watchType, or "" and nil. A watcher advertising no type (a
// pre-upgrade daprd) is answered by any. Must be called with mu held.
func (e *executor) cancelForLocked(watchType string) (string, *cancelRecord) {
	if watchType != "" {
		return watchType, e.cancels[watchType]
	}
	for t, c := range e.cancels {
		return t, c
	}
	return "", nil
}

// tryDeactivate requests deactivation without ever blocking the caller: the
// deactivation queue is drained serially and each item waits on the actor's
// wait group, which the caller is currently holding. If the queue is full the
// actor simply stays in the table until HaltNonHosted or shutdown reaps it.
func (e *executor) tryDeactivate() {
	select {
	case e.deactivateCh <- e:
	default:
	}
}

// enter adds a call to wg unless the actor is closed. It holds mu, under
// which deactivate closes the actor, so no Add can race wg.Wait.
func (e *executor) enter() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closedLocked() {
		return targeterrors.NewClosed("executor")
	}
	e.wg.Add(1)
	return nil
}

func (e *executor) InvokeReminder(ctx context.Context, reminder *actorapi.Reminder) error {
	return errors.New("reminders are not implemented")
}

func (e *executor) InvokeTimer(ctx context.Context, reminder *actorapi.Reminder) error {
	return errors.New("timers are not implemented")
}

// Deactivate retires an idle actor. What it still holds goes to the key's
// owner, which is this host, so it lands on a fresh actor.
func (e *executor) Deactivate(ctx context.Context) error {
	e.retire(ctx)
	return nil
}

// halt retires an actor that this host no longer serves: placement moved its
// key, or the type left this host. A completion or cancellation still parked
// on it was waiting for a watcher that has not attached yet, often one whose
// stream the rebalance drain cancelled and that is retrying. That watcher
// attaches on the key's new owner, so the parked result goes there.
func (e *executor) halt(ctx context.Context) {
	e.retire(ctx)
}

// retire closes the actor and hands off what was still parked on it. Every
// retirement does: a completion that this actor accepted must not be dropped
// with it.
func (e *executor) retire(ctx context.Context) {
	parked, canc := e.deactivate()
	if len(parked) > 0 || len(canc) > 0 {
		e.handOff(ctx, parked, canc)
	}
}

// deactivate closes the actor and returns what was still parked on it: the
// completions in the channel and the displaced slot, and the recorded
// cancellation that nothing served.
func (e *executor) deactivate() ([]*internalsv1pb.InternalInvokeResponse, []parkedCancel) {
	if !e.closed.CompareAndSwap(false, true) {
		return nil, nil
	}

	// Close under mu, where every park happens, so nothing can park after
	// the drain. wg.Wait stays outside: in-flight invocations hold wg and
	// may be waiting on mu.
	e.mu.Lock()
	close(e.closeCh)
	e.table.Delete(e.actorID)
	parked := e.drainAllLocked(nil)
	e.mu.Unlock()
	e.wg.Wait()

	// A watch stream that was sending when the actor closed holds the wait
	// group, and puts its completion back if the send fails: take what it
	// put back once it has returned. Nothing else parks on a closed actor.
	// The recorded cancellation is read here too: a watch stream whose
	// cancellation send failed restores it.
	e.mu.Lock()
	parked = e.drainAllLocked(parked)
	var canc []parkedCancel
	for t, c := range e.cancels {
		if !c.served && c.movable {
			canc = append(canc, parkedCancel{taskType: t, handoffs: c.handoffs, at: c.at})
		}
	}
	e.mu.Unlock()

	return parked, canc
}

// drainAllLocked appends to parked, and removes, every completion the actor
// holds: held, displaced and in the channel. Must be called with mu held.
func (e *executor) drainAllLocked(parked []*internalsv1pb.InternalInvokeResponse) []*internalsv1pb.InternalInvokeResponse {
	parked = append(parked, e.held...)
	e.held = nil
	if e.displaced != nil {
		parked = append(parked, e.displaced)
		e.displaced = nil
	}
	return e.drainParked(parked)
}

func (e *executor) drainParked(parked []*internalsv1pb.InternalInvokeResponse) []*internalsv1pb.InternalInvokeResponse {
	for {
		select {
		case d := <-e.completeCh:
			parked = append(parked, d)
		default:
			return parked
		}
	}
}

func (e *executor) InvokeStream(ctx context.Context,
	req *internalsv1pb.InternalInvokeRequest,
	stream func(*internalsv1pb.InternalInvokeResponse) (bool, error),
) error {
	if err := e.enter(); err != nil {
		return err
	}
	defer e.wg.Done()

	switch req.GetMessage().GetMethod() {
	case MethodWatchComplete:
		return e.watchComplete(ctx, req, stream)
	default:
		return errors.New("unknown method: " + req.GetMessage().GetMethod())
	}
}

func (e *executor) watchComplete(ctx context.Context, req *internalsv1pb.InternalInvokeRequest, stream func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
	defer func() {
		// A displaced completion still needs the actor alive for its own
		// waiter, and a held one for its watcher's next stream or its
		// acknowledgement; skip deactivation until they are consumed.
		// Anything else parked here moves to a fresh actor when this one
		// retires. Non-blocking: a blocking send can deadlock when the queue
		// is full and its consumer is waiting on this actor's wait group,
		// which this stream holds.
		e.mu.Lock()
		idle := e.idleLocked()
		e.mu.Unlock()
		if idle {
			e.tryDeactivate()
		}
	}()

	select {
	case e.watchLock <- struct{}{}:
	case <-e.closeCh:
		return targeterrors.NewClosed("executor")
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() {
		<-e.watchLock
	}()

	// A watcher advertising no type (a pre-upgrade daprd) takes whatever is
	// held and applies its own type check stream-side.
	watchType := ""
	if v, ok := req.GetMetadata()[MetadataTaskType]; ok && len(v.GetValues()) > 0 {
		watchType = v.GetValues()[0]
	}
	forWatcher := func(d *internalsv1pb.InternalInvokeResponse) bool {
		pt := parkedTaskType(d)
		return watchType == "" || pt == "" || pt == watchType
	}
	_, acks := req.GetMetadata()[MetadataWatchAcks]

	// take handles a completion received from the channel: it serves it if
	// it is this watcher's, and reports whether the stream is done.
	// Otherwise the colliding other task type's completion (a workflow
	// instance ID equal to an activity actor ID) belongs to a different
	// waiter: it keeps it in the displaced slot, as claim does, and the
	// watcher waits for its own. A claim of the other type can have
	// displaced one for this watcher while it waited: that one is served.
	take := func(d *internalsv1pb.InternalInvokeResponse) (bool, error) {
		e.mu.Lock()
		e.slotFreedLocked()
		if forWatcher(d) {
			e.mu.Unlock()
			return true, e.send(stream, d, acks)
		}
		mine := e.displaced
		e.displaced = d
		e.mu.Unlock()
		if mine != nil && forWatcher(mine) {
			return true, e.send(stream, mine, acks)
		}
		return false, nil
	}

	for {
		// A completion an earlier stream took but did not settle goes first:
		// it is older than anything displaced or in the channel. A
		// completion displaced by a wrong-type claim never reaches the
		// channel select below: hand it to the first watcher whose type
		// matches.
		e.mu.Lock()
		if d := e.takeHeldLocked(forWatcher); d != nil {
			e.mu.Unlock()
			return e.send(stream, d, acks)
		}
		if d := e.displaced; d != nil && forWatcher(d) {
			e.displaced = nil
			e.mu.Unlock()
			return e.send(stream, d, acks)
		}
		cancelType, canc := e.cancelForLocked(watchType)
		cancelled := e.cancelCh
		e.mu.Unlock()

		if canc != nil {
			// A completion already parked is the task's result, which beats
			// its cancellation: the cancellation would run the task again.
			select {
			case d := <-e.completeCh:
				if done, err := take(d); done {
					return err
				}
				continue
			default:
			}
			return e.sendCancel(stream, cancelType, canc)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-e.closeCh:
			return targeterrors.NewClosed("executor")
		case <-cancelled:
			// A cancellation was recorded: the loop checks whether it is
			// for this watcher.
		case d := <-e.completeCh:
			if done, err := take(d); done {
				return err
			}
		}
	}
}

func (e *executor) Key() string {
	return e.actorType + actorapi.DaprSeparator + e.actorID
}

func (e *executor) Type() string {
	return e.actorType
}

func (e *executor) ID() string {
	return e.actorID
}
