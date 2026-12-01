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

package pull

import (
	"slices"

	"github.com/diagridio/go-etcd-cron/api"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/monitoring"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
)

// HandleTrigger dispatches a pull-flagged actor reminder trigger to a sidecar
// with a free slot, or parks it until one frees. It returns false when pull
// dispatch does not apply, and the caller routes the trigger as usual. That is
// a trigger that is not a pull actor reminder, an actor type no sidecar reports
// slots for, or a workflow turn whose owner reports none.
func (d *Dispatcher) HandleTrigger(req *loops.TriggerRequest) bool {
	meta := req.Job.GetMetadata()
	if !meta.GetPull() {
		return false
	}
	actor := meta.GetTarget().GetActor()
	if actor == nil {
		return false
	}
	if c := d.claims[req.Job.GetKey()]; c != nil {
		d.takeClaimed(req.Job.GetKey(), c, req)
		return true
	}
	if len(d.pools[actor.GetType()]) == 0 {
		log.Debugf("Pull trigger %s has no eligible sidecar for its actor type; using regular routing", req.Job.GetName())
		return false
	}
	switch out, throttledKey := d.tryDispatch(req); out {
	case declined:
		log.Debugf("Pull trigger %s: the owner of actor %s offers no slots; using regular routing", req.Job.GetName(), actor.GetId())
		return false
	case held:
		d.park(req, throttledKey, false)
	}
	return true
}

// park queues req until a sidecar has a free slot. At MaxParked a new trigger
// of a higher level evicts the newest parked trigger of the lowest level that
// has one not yet refused by a sidecar, and the evicted trigger is resolved
// FAILED. Otherwise the new trigger is resolved FAILED. Either way the failure
// policy retries it later. An admitted trigger, which a sidecar refused, is
// parked regardless and is never evicted.
func (d *Dispatcher) park(req *loops.TriggerRequest, throttledKey string, admitted bool) {
	actor := req.Job.GetMetadata().GetTarget().GetActor()
	q, ok := d.pending[actor.GetType()]
	if !ok {
		q = newQueue(d.opts.MaxParked)
		d.pending[actor.GetType()] = q
	}
	// A new arrival may be able to go where the parked ones could not.
	delete(d.ownerBound, actor.GetType())
	// A parked turn waits long enough for placement tables to agree.
	req.Redirects = 0
	evicted, ok := q.enqueue(req, admitted)
	if !ok {
		req.ResultFn(api.TriggerResponseResult_FAILED)
		return
	}
	if evicted != nil {
		log.Debugf("Evicted parked pull trigger %s for a higher priority one: %d waiting", evicted.Job.GetName(), q.len())
		d.backlog.add(evicted, -1)
		evicted.ResultFn(api.TriggerResponseResult_FAILED)
	}
	// A workflow turn with a known owner can only take that owner's slot.
	log.Debugf("Parked pull trigger %s for actor %s: no free slot it can take on %d eligible sidecars (%d waiting)", req.Job.GetName(), actor.GetId(), len(d.pools[actor.GetType()]), q.len())
	// Waiting for a sidecar slot is the backlog gauge's job; only a shared
	// type or per-name gate counts as a concurrency throttle.
	if throttledKey != "" {
		monitoring.RecordConcurrencyThrottled(throttledKey)
	}
	d.backlog.add(req, 1)
}

// outcome is what tryDispatch did with a trigger: sent to a sidecar, held for
// a slot or gate, or declined because the turn's owner offers no pull slots.
// A declined trigger takes the regular reminder path to the owner.
type outcome int

const (
	sent outcome = iota
	held
	declined
)

// tryDispatch hands req to the eligible sidecar with the most free slots, or a
// workflow turn to its owner's sidecar, once its gates are acquired. When it
// holds req it holds no gate and returns the full gate key, or "" when no
// sidecar had a free slot.
func (d *Dispatcher) tryDispatch(req *loops.TriggerRequest) (outcome, string) {
	owner, routed := d.ownerOf(req)
	var p *pool
	var ok bool
	switch {
	case routed && owner == nil:
		return declined, ""
	case routed:
		p, ok = owner, owner.credit > 0
	default:
		p, ok = d.pickPool(req.Job.GetMetadata().GetTarget().GetActor().GetType())
	}
	if !ok {
		return held, ""
	}
	dispatched, throttledKey := d.dispatch(req, p, true)
	if !dispatched {
		return held, throttledKey
	}
	return sent, ""
}

// redispatch routes a trigger a sidecar handed back.
func (d *Dispatcher) redispatch(req *loops.TriggerRequest) {
	if len(d.pools[req.Job.GetMetadata().GetTarget().GetActor().GetType()]) == 0 {
		d.opts.Requeue(req)
		return
	}
	switch out, throttledKey := d.tryDispatch(req); out {
	case declined:
		d.opts.Requeue(req)
	case held:
		d.park(req, throttledKey, true)
	}
}

// ownerOf returns the pool of the sidecar that owns req's workflow, and whether
// req must go there. An owner a sidecar named in a REDIRECTED answer comes
// before the one placement tells, since the sidecar runs by its own table. The
// pool is nil when the owner offers no slots. A learned one from before the
// last membership change is forgotten instead, since it may have left.
func (d *Dispatcher) ownerOf(req *loops.TriggerRequest) (*pool, bool) {
	meta := req.Job.GetMetadata()
	actor := meta.GetTarget().GetActor()
	if !isWorkflowType(actor.GetType()) {
		return nil, false
	}
	key := ownerKey{actorType: actor.GetType(), actorID: actor.GetId()}
	hit, cached := d.owners[key]
	if !cached {
		if el, ok := d.learned[key]; ok {
			lo := el.Value.(learnedOwner)
			d.recent.MoveToFront(el)
			hit.addr, hit.ok, hit.learned = lo.addr, true, true
			hit.stale = lo.membership != d.membership[actor.GetType()]
		} else if d.opts.Owner != nil {
			hit.addr, hit.ok = d.opts.Owner(actor.GetType(), actor.GetId())
		}
		if d.owners != nil {
			d.owners[key] = hit
		}
	}
	if !hit.ok {
		return nil, false
	}
	for _, p := range d.pools[actor.GetType()] {
		if p.addr != hit.addr {
			continue
		}
		// Placement may have moved the workflow. A full owner cannot say so, so
		// the turn goes to a free sidecar to ask.
		if hit.stale && p.credit == 0 && d.hasCredit(actor.GetType()) {
			d.forget(actor.GetType(), actor.GetId())
			return nil, false
		}
		return p, true
	}
	if hit.learned && hit.stale {
		d.forget(actor.GetType(), actor.GetId())
		return nil, false
	}
	return nil, true
}

// maxLearned bounds the owners learned from REDIRECTED answers. At the bound
// the one used longest ago is forgotten.
const maxLearned = 100_000

// learn remembers the owner a sidecar named for a workflow. If placement moves
// the workflow, the old owner redirects the next turn and the new owner
// replaces this one.
func (d *Dispatcher) learn(actorType, actorID, owner string) {
	key := ownerKey{actorType: actorType, actorID: actorID}
	lo := learnedOwner{key: key, addr: owner, membership: d.membership[actorType]}
	if el, ok := d.learned[key]; ok {
		el.Value = lo
		d.recent.MoveToFront(el)
		return
	}
	if d.recent.Len() >= maxLearned {
		oldest := d.recent.Back()
		delete(d.learned, oldest.Value.(learnedOwner).key)
		d.recent.Remove(oldest)
	}
	d.learned[key] = d.recent.PushFront(lo)
}

func (d *Dispatcher) forget(actorType, actorID string) {
	key := ownerKey{actorType: actorType, actorID: actorID}
	if el, ok := d.learned[key]; ok {
		d.recent.Remove(el)
		delete(d.learned, key)
	}
	delete(d.owners, key)
}

type ownerKey struct {
	actorType string
	actorID   string
}

type ownerHit struct {
	addr    string
	ok      bool
	learned bool
	// stale: learned before the last sidecar of the type joined or left.
	stale bool
}

// takeClaimed resolves the trigger of a claimed reminder with the result its
// sidecar already sent, or hands it to that sidecar without taking a slot,
// so it joins the running activity. Otherwise the trigger is held on the
// claim, not parked: regular routing or another sidecar would run it a
// second time, and resolving it undeliverable makes the cron fire it again
// at once.
func (d *Dispatcher) takeClaimed(key string, c *claim, req *loops.TriggerRequest) {
	if c.status != nil {
		d.resolveClaim(key, c, req, *c.status)
		return
	}
	if p := d.poolOf(req.Job.GetMetadata().GetTarget().GetActor().GetType(), c.sidecar); p != nil {
		if dispatched, _ := d.dispatch(req, p, false); dispatched {
			delete(d.claims, key)
			return
		}
	}
	c.req = req
}

// resolveClaim resolves req with the result its sidecar sent.
func (d *Dispatcher) resolveClaim(key string, c *claim, req *loops.TriggerRequest, status schedulerv1pb.WatchJobsRequestResultStatus) {
	d.dropClaim(key, c)
	if status == schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS {
		req.ResultFn(api.TriggerResponseResult_SUCCESS)
	} else {
		req.ResultFn(api.TriggerResponseResult_FAILED)
	}
}

// dropClaim forgets c. The loop may have been kept only for its result.
func (d *Dispatcher) dropClaim(key string, c *claim) {
	delete(d.claims, key)
	if c.timer != nil {
		c.timer.Stop()
	}
	d.opts.Idle()
}

// dispatch hands req to p's newest stream once its type and per-name gates
// are acquired, taking one of p's slots when takeSlot, and tracks it until
// resolved. When it does not dispatch it leaves no gate held and returns the
// gate key that was full.
func (d *Dispatcher) dispatch(req *loops.TriggerRequest, p *pool, takeSlot bool) (dispatched bool, throttledKey string) {
	// The sidecar's newest stream: an older one may be draining.
	streamIDx := p.streams[len(p.streams)-1]
	streamLoop, ok := d.opts.StreamLoop(streamIDx)
	if !ok {
		return false, ""
	}
	gateKeys, full, ok := d.opts.AcquireGates(req)
	if !ok {
		return false, full
	}
	if takeSlot {
		p.credit--
	}

	actor := req.Job.GetMetadata().GetTarget().GetActor()
	f := &flight{
		sidecar:   p.sidecar,
		actorType: actor.GetType(),
		key:       req.Job.GetKey(),
		req:       req,
		gateKeys:  gateKeys,
		slot:      takeSlot,
		reports:   p.reports,
	}
	sc := d.sidecarFor(p.sidecar)
	if stale := sc.flights[f.key]; stale != nil {
		// The job was overwritten and fired again before its earlier
		// delivery resolved. Nothing finds a replaced flight again, so it is
		// resolved now to release its gates. The cron drops the result of an
		// old job version, and endFlight skips a replaced flight, so the
		// gauge is released here.
		d.inflight.add(stale.req, -1)
		stale.req.ResultFn(api.TriggerResponseResult_UNDELIVERABLE)
	}
	sc.flights[f.key] = f
	d.inflight.add(req, 1)

	cronFn := req.ResultFn
	req.ResultFn = func(result api.TriggerResponseResult) {
		if !f.done.CompareAndSwap(false, true) {
			return
		}
		// Queued before the cron learns the result, so the flight has ended
		// before the cron can fire the reminder again.
		d.opts.Loop.Enqueue(&loops.ConnRun{Fn: func() {
			d.endFlight(f)
			d.opts.ReleaseGates(gateKeys)
		}})
		cronFn(result)
	}
	req.Repark = func() {
		if !f.done.CompareAndSwap(false, true) {
			return
		}
		d.opts.Loop.Enqueue(&loops.ConnRun{Fn: func() {
			d.repark(f, cronFn, gateKeys)
		}})
	}
	req.Redirect = func(owner string) {
		if !f.done.CompareAndSwap(false, true) {
			return
		}
		d.opts.Loop.Enqueue(&loops.ConnRun{Fn: func() {
			d.redirect(f, cronFn, gateKeys, owner)
		}})
	}
	req.Orphan = func() {
		if f.done.Load() {
			return
		}
		d.opts.Loop.Enqueue(&loops.ConnRun{Fn: func() {
			d.orphan(f)
		}})
	}

	log.Debugf("Dispatching pull trigger %s for actor %s to stream %d (sidecar %s, %d slots left)", req.Job.GetName(), actor.GetId(), streamIDx, p.sidecar, p.credit)
	streamLoop.Enqueue(req)
	return true, ""
}

// pickPool returns the eligible sidecar pool for actorType with the most free
// slots. Ties go to the first found from a rotating start, so equally loaded
// sidecars take turns.
func (d *Dispatcher) pickPool(actorType string) (*pool, bool) {
	pools := d.pools[actorType]
	n := len(pools)
	if n == 0 {
		return nil, false
	}

	d.rotate++
	var best *pool
	for i := range n {
		p := pools[(d.rotate+i)%n]
		if len(p.streams) > 0 && p.credit > 0 && (best == nil || p.credit > best.credit) {
			best = p
		}
	}
	return best, best != nil
}

func (d *Dispatcher) hasCredit(actorType string) bool {
	return slices.ContainsFunc(d.pools[actorType], func(p *pool) bool { return p.credit > 0 })
}

func (d *Dispatcher) poolOf(actorType, id string) *pool {
	for _, p := range d.pools[actorType] {
		if p.sidecar == id {
			return p
		}
	}
	return nil
}

// Drain hands held claimed triggers to their sidecars, then dispatches as
// many parked pull triggers as capacity allows, one group-fair rotation at a
// time per actor type, until no sidecar has a free slot.
// ponytail: while a per-name gate is full and a sidecar has a free slot,
// every release retries the head of each parked group, O(groups) per
// release; index parked triggers by the gate blocking them if that shows up.
func (d *Dispatcher) Drain() {
	d.drain(false)
}

// DrainReleased is Drain after gates were released. It skips an actor type
// whose parked triggers all wait for their owner's slot, which a gate release
// does not free.
func (d *Dispatcher) DrainReleased() {
	d.drain(true)
}

func (d *Dispatcher) drain(released bool) {
	d.owners = make(map[ownerKey]ownerHit)
	defer func() { d.owners = nil }()

	for key, c := range d.claims {
		if c.req != nil {
			d.takeClaimed(key, c, c.req)
		}
	}
	for actorType, q := range d.pending {
		if released && d.ownerBound[actorType] {
			continue
		}
		delete(d.ownerBound, actorType)
		if q.len() == 0 {
			delete(d.pending, actorType)
			continue
		}
		if len(d.pools[actorType]) == 0 {
			// No sidecar can take pull work for this type any more: hand the
			// triggers back to the cron so they retry once one reconnects.
			q.drainAll(func(req *loops.TriggerRequest) {
				d.backlog.add(req, -1)
				req.ResultFn(api.TriggerResponseResult_UNDELIVERABLE)
			})
			delete(d.pending, actorType)
			continue
		}
		gateBlocked := d.drainType(actorType, q)
		if q.len() == 0 {
			delete(d.pending, actorType)
		} else if !gateBlocked && d.hasCredit(actorType) {
			d.ownerBound[actorType] = true
		}
	}
}

// drainType dispatches q's triggers while a sidecar has a free slot, and hands
// workflow turns whose owner offers no slots to regular routing. It reports
// whether a gate held a trigger back.
func (d *Dispatcher) drainType(actorType string, q *queue) (gateBlocked bool) {
	for {
		typeFull := false
		// Keyed by job: a head refused in one rotation is offered again in
		// the next.
		var requeue map[string]struct{}
		for d.hasCredit(actorType) && !typeFull && q.tryDispatchOne(func(req *loops.TriggerRequest) bool {
			if typeFull {
				return false
			}
			out, full := d.tryDispatch(req)
			// Removed below rather than here, so its name is not charged a
			// dispatch.
			if out == declined {
				if requeue == nil {
					requeue = make(map[string]struct{})
				}
				requeue[req.Job.GetKey()] = struct{}{}
				return false
			}
			if out == sent {
				d.backlog.add(req, -1)
			}
			gateBlocked = gateBlocked || full != ""
			// Every group needs the actor type gate, so once it is full
			// the rest of the rotation cannot dispatch either.
			typeFull = full == actorType
			return out == sent
		}) {
		}
		gateBlocked = gateBlocked || typeFull
		if len(requeue) == 0 {
			return gateBlocked
		}
		for key := range requeue {
			if req := q.remove(key); req != nil {
				d.backlog.add(req, -1)
				d.opts.Requeue(req)
			}
		}
		// A requeued workflow's next workflow turn is now at its head.
	}
}
