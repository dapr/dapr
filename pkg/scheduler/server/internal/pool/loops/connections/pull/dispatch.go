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

// HandleTrigger dispatches a pull-flagged actor reminder trigger against a
// slot a sidecar granted, or parks it until one is. It returns false when
// pull dispatch does not apply (not a pull trigger, not an actor target, or
// no connected sidecar grants slots for the actor type), in which case the
// caller routes the trigger as usual.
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

	if dispatched, throttledKey := d.tryDispatch(req); !dispatched {
		d.park(req, throttledKey)
	}
	return true
}

// park queues req until a sidecar grants a slot. At MaxParked a higher level
// req evicts the newest trigger of the lowest level, otherwise req is resolved
// FAILED. Either way the failure policy retries the loser.
func (d *Dispatcher) park(req *loops.TriggerRequest, throttledKey string) {
	actor := req.Job.GetMetadata().GetTarget().GetActor()
	q, ok := d.pending[actor.GetType()]
	if !ok {
		q = newQueue(d.opts.MaxParked)
		d.pending[actor.GetType()] = q
	}
	evicted, ok := q.enqueue(req)
	if !ok {
		req.ResultFn(api.TriggerResponseResult_FAILED)
		return
	}
	d.markDirty(actor.GetType())
	if evicted != nil {
		log.Debugf("Evicted parked pull trigger %s for a higher priority one: %d waiting", evicted.Job.GetName(), q.len())
		d.backlog.add(evicted, -1)
		evicted.ResultFn(api.TriggerResponseResult_FAILED)
	}
	log.Debugf("Parked pull trigger %s for actor %s: no slot granted by %d eligible sidecars (%d waiting)", req.Job.GetName(), actor.GetId(), len(d.pools[actor.GetType()]), q.len())
	// Waiting for a sidecar slot is the backlog gauge's job; only a shared
	// type or per-name gate counts as a concurrency throttle. A trigger that
	// met a full gate had a granted slot, which any other parked trigger
	// would have taken already, so the type is blocked.
	if throttledKey != "" {
		monitoring.RecordConcurrencyThrottled(throttledKey)
		d.blocked[actor.GetType()] = true
	} else {
		delete(d.blocked, actor.GetType())
	}
	d.backlog.add(req, 1)
}

// tryDispatch hands req to the stream holding the most granted slots. If it
// doesn't dispatch it holds no gate and returns the full gate key, or "" when
// no stream holds a grant.
func (d *Dispatcher) tryDispatch(req *loops.TriggerRequest) (dispatched bool, throttledKey string) {
	p, g, ok := d.pickGrants(req.Job.GetMetadata().GetTarget().GetActor().GetType())
	if !ok {
		return false, ""
	}
	return d.dispatch(req, p, g)
}

// takeClaimed resolves the trigger of a claimed reminder with the result its
// sidecar already sent, or hands it to that sidecar without using a grant,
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
		if dispatched, _ := d.dispatch(req, p, nil); dispatched {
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

// dispatch hands req to p once its gates are acquired and tracks it until
// resolved. With g it uses one of g's slots and goes on g's stream. Without,
// it goes on p's newest stream, since an older one may be draining. If it
// doesn't dispatch it holds no gate and returns the full gate key.
func (d *Dispatcher) dispatch(req *loops.TriggerRequest, p *pool, g *grants) (dispatched bool, throttledKey string) {
	streamIDx := p.streams[len(p.streams)-1].idx
	if g != nil {
		streamIDx = g.idx
	}
	streamLoop, ok := d.opts.StreamLoop(streamIDx)
	if !ok {
		return false, ""
	}
	gateKeys, full, ok := d.opts.AcquireGates(req)
	if !ok {
		return false, full
	}
	if g != nil {
		g.credit--
	}
	req.Granted = g != nil

	actor := req.Job.GetMetadata().GetTarget().GetActor()
	f := &flight{
		sidecar:   p.sidecar,
		actorType: actor.GetType(),
		key:       req.Job.GetKey(),
		req:       req,
		gateKeys:  gateKeys,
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
	req.Orphan = func() {
		if f.done.Load() {
			return
		}
		d.opts.Loop.Enqueue(&loops.ConnRun{Fn: func() {
			d.orphan(f)
		}})
	}

	log.Debugf("Dispatching pull trigger %s for actor %s to stream %d (sidecar %s, granted %t)", req.Job.GetName(), actor.GetId(), streamIDx, p.sidecar, req.Granted)
	streamLoop.Enqueue(req)
	return true, ""
}

// pickGrants returns the stream for actorType holding the most granted slots,
// and its pool. Ties rotate so equally loaded sidecars take turns.
func (d *Dispatcher) pickGrants(actorType string) (*pool, *grants, bool) {
	pools := d.pools[actorType]
	n := len(pools)
	if n == 0 {
		return nil, nil, false
	}
	d.rotate++
	var (
		bestPool *pool
		best     *grants
	)
	for i := range n {
		p := pools[(d.rotate+i)%n]
		for _, g := range p.streams {
			if g.credit > 0 && (best == nil || g.credit > best.credit) {
				bestPool, best = p, g
			}
		}
	}
	return bestPool, best, best != nil
}

func (d *Dispatcher) hasCredit(actorType string) bool {
	return slices.ContainsFunc(d.pools[actorType], func(p *pool) bool {
		return slices.ContainsFunc(p.streams, func(g *grants) bool { return g.credit > 0 })
	})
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
// many parked pull triggers as the granted slots allow, one group-fair
// rotation at a time per actor type. A type left with parked triggers and
// granted slots is blocked on a full gate. It asks for no slots until a gate
// release runs Drain again, so slots aren't granted just to come back.
// While a per-name gate is full and a slot is granted, every
// release retries the head of each parked group, O(groups) per release.
// Index parked triggers by the gate blocking them if that shows up.
func (d *Dispatcher) Drain() {
	for key, c := range d.claims {
		if c.req != nil {
			d.takeClaimed(key, c, c.req)
		}
	}
	for actorType := range d.blocked {
		delete(d.blocked, actorType)
		d.markDirty(actorType)
	}
	for actorType, q := range d.pending {
		d.markDirty(actorType)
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
		typeFull := false
		for d.hasCredit(actorType) && !typeFull && q.tryDispatchOne(func(req *loops.TriggerRequest) bool {
			if typeFull {
				return false
			}
			dispatched, full := d.tryDispatch(req)
			if dispatched {
				d.backlog.add(req, -1)
			}
			// Every group needs the actor type gate, so once it is full
			// the rest of the rotation cannot dispatch either.
			typeFull = full == actorType
			return dispatched
		}) {
		}
		if q.len() == 0 {
			delete(d.pending, actorType)
		} else if d.hasCredit(actorType) {
			d.blocked[actorType] = true
		}
	}
}
