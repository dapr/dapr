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
	switch out, throttledKey, owner := d.tryDispatch(req); out {
	case declined:
		log.Debugf("Pull trigger %s: the owner of actor %s offers no slots; using regular routing", req.Job.GetName(), actor.GetId())
		return false
	case held:
		d.park(req, throttledKey, owner, false)
	}
	return true
}

// park queues req in the lane of owner until a sidecar has a free slot. At
// MaxParked a new trigger of a higher level evicts the newest parked trigger
// of the lowest level that has one not yet refused by a sidecar, and the
// evicted trigger is resolved FAILED. Otherwise the new trigger is resolved
// FAILED. Either way the failure policy retries it later. An admitted
// trigger, which a sidecar refused, is parked regardless and is never
// evicted.
func (d *Dispatcher) park(req *loops.TriggerRequest, throttledKey, owner string, admitted bool) {
	actor := req.Job.GetMetadata().GetTarget().GetActor()
	q, ok := d.pending[actor.GetType()]
	if !ok {
		q = newQueue(d.opts.MaxParked)
		d.pending[actor.GetType()] = q
	}
	// A parked turn waits long enough for placement tables to agree.
	req.Redirects = 0
	evicted, ok := q.enqueue(req, owner, admitted)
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
// sidecar had a free slot. owner is the address of the sidecar a workflow
// turn is bound to, or "" when any sidecar can take req.
func (d *Dispatcher) tryDispatch(req *loops.TriggerRequest) (out outcome, throttledKey, owner string) {
	actor := req.Job.GetMetadata().GetTarget().GetActor()
	ownerPool, routed := d.ownerOf(actor.GetType(), actor.GetId())
	var p *pool
	var ok bool
	switch {
	case routed && ownerPool == nil:
		return declined, "", ""
	case routed:
		p, ok, owner = ownerPool, ownerPool.credit > 0, ownerPool.addr
	default:
		p, ok = d.pickPool(actor.GetType())
	}
	if !ok {
		return held, "", owner
	}
	dispatched, throttledKey := d.dispatch(req, p, true)
	if !dispatched {
		return held, throttledKey, owner
	}
	return sent, "", owner
}

// redispatch routes a trigger a sidecar handed back.
func (d *Dispatcher) redispatch(req *loops.TriggerRequest) {
	if len(d.pools[req.Job.GetMetadata().GetTarget().GetActor().GetType()]) == 0 {
		d.opts.Requeue(req)
		return
	}
	switch out, throttledKey, owner := d.tryDispatch(req); out {
	case declined:
		d.opts.Requeue(req)
	case held:
		d.park(req, throttledKey, owner, true)
	}
}

// ownerOf returns the pool of the sidecar that owns a workflow, and whether
// its turns must go there. An owner a sidecar named in a REDIRECTED answer
// comes before the one placement tells, since the sidecar runs by its own
// table. The pool is nil when the owner offers no slots. A learned one from
// before the last membership change whose sidecar is full or gone is
// forgotten instead: placement may have moved the workflow, a full owner
// cannot say so, and the first free sidecar can.
func (d *Dispatcher) ownerOf(actorType, actorID string) (*pool, bool) {
	if !isWorkflowType(actorType) {
		return nil, false
	}
	key := ownerKey{actorType: actorType, actorID: actorID}
	hit, cached := d.owners[key]
	if !cached {
		if el, ok := d.learned[key]; ok {
			lo := el.Value.(learnedOwner)
			d.recent.MoveToFront(el)
			hit.addr, hit.ok, hit.learned = lo.addr, true, true
			hit.stale = lo.membership != d.membership[actorType]
		} else if d.opts.Owner != nil {
			hit.addr, hit.ok = d.opts.Owner(actorType, actorID)
		}
		if d.owners != nil {
			d.owners[key] = hit
		}
	}
	if !hit.ok {
		return nil, false
	}
	for _, p := range d.pools[actorType] {
		if p.addr != hit.addr {
			continue
		}
		if hit.stale && p.credit == 0 {
			d.forget(actorType, actorID)
			return nil, false
		}
		return p, true
	}
	if hit.learned && hit.stale {
		d.forget(actorType, actorID)
		return nil, false
	}
	return nil, true
}

// placeInstance puts the parked turns of a workflow in the lane of its owner
// now, or hands them to regular routing when the owner offers no slots. It
// returns the lane they are parked in, and false when they were handed off.
func (d *Dispatcher) placeInstance(actorType string, q *queue, inst string) (lane string, parked bool) {
	switch owner, routed := d.ownerOf(actorType, inst); {
	case routed && owner == nil:
		for _, req := range q.removeInstance(inst) {
			d.backlog.add(req, -1)
			d.opts.Requeue(req)
		}
		return "", false
	case routed:
		q.moveToLane(inst, owner.addr)
		return owner.addr, true
	default:
		q.moveToLane(inst, "")
		return "", true
	}
}

// placeWorkflow moves a workflow's parked turns after its owner was learned or
// forgotten, and offers the lane they moved to while its owner has a free slot.
func (d *Dispatcher) placeWorkflow(actorType, actorID string) {
	q, ok := d.pending[actorType]
	if !ok {
		return
	}
	if lane, parked := d.placeInstance(actorType, q, instanceKey(actorType, actorID)); parked && d.laneCanGo(actorType, lane) {
		d.drainLanes(actorType, q, []string{lane})
	}
	if q.len() == 0 {
		delete(d.pending, actorType)
	}
}

// maxLearned bounds the owners learned from REDIRECTED answers. At the bound
// the one used longest ago is forgotten, and that is the only cleanup: the
// reminders a finished workflow deletes go to the cron, not through this
// loop, so its entry stays until it drifts to the back.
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

func (d *Dispatcher) poolByAddr(actorType, addr string) *pool {
	for _, p := range d.pools[actorType] {
		if p.addr == addr {
			return p
		}
	}
	return nil
}

// Drain hands held claimed triggers to their sidecars, then dispatches as
// many parked pull triggers as free slots allow. It is called when a sidecar
// joined or left or placement changed, any of which can move a workflow, so
// it first puts each parked workflow in the lane of its owner now.
// ponytail: while a per-name gate is full and a sidecar has a free slot,
// every release retries the head of each parked group, O(groups) per
// release; index parked triggers by the gate blocking them if that shows up.
func (d *Dispatcher) Drain() {
	d.drain(true)
}

// DrainReleased is Drain after gates were released, which moves no workflow.
func (d *Dispatcher) DrainReleased() {
	d.drain(false)
}

func (d *Dispatcher) drain(retag bool) {
	d.owners = make(map[ownerKey]ownerHit)
	defer func() { d.owners = nil }()

	for key, c := range d.claims {
		if c.req != nil {
			d.takeClaimed(key, c, c.req)
		}
	}
	for actorType, q := range d.pending {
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
		if retag {
			d.retag(actorType, q)
		}
		d.drainLanes(actorType, q, d.lanesWithCredit(actorType))
		if q.len() == 0 {
			delete(d.pending, actorType)
		}
	}
}

// drainFor dispatches the parked triggers a freed slot of p can take: the
// workflow turns parked for p and the triggers any sidecar can take. The
// turns parked for other sidecars are not touched.
func (d *Dispatcher) drainFor(actorType string, p *pool) {
	q, ok := d.pending[actorType]
	if !ok {
		return
	}
	d.owners = make(map[ownerKey]ownerHit)
	defer func() { d.owners = nil }()

	lanes := []string{""}
	if p.addr != "" {
		lanes = []string{p.addr, ""}
	}
	d.drainLanes(actorType, q, lanes)
	if q.len() == 0 {
		delete(d.pending, actorType)
	}
}

// retag puts each parked workflow in the lane of its owner now, and drops
// the lanes of sidecars that left. A lane is right between retags: a turn is
// parked in the lane of its owner at the time, the owner changes only when a
// sidecar joins or leaves or placement changes, which all end in Drain, or
// when a sidecar's answer teaches or unteaches an owner, which places that
// workflow at once.
func (d *Dispatcher) retag(actorType string, q *queue) {
	if !isWorkflowType(actorType) {
		return
	}
	for _, inst := range q.instances() {
		d.placeInstance(actorType, q, inst)
	}
	q.dropLanes(func(owner string) bool { return d.poolByAddr(actorType, owner) != nil })
}

// lanesWithCredit lists "" and the address of every sidecar with a free slot.
func (d *Dispatcher) lanesWithCredit(actorType string) []string {
	lanes := []string{""}
	for _, p := range d.pools[actorType] {
		if p.credit > 0 && p.addr != "" && !slices.Contains(lanes, p.addr) {
			lanes = append(lanes, p.addr)
		}
	}
	return lanes
}

// laneCanGo reports whether a free slot can take a trigger of the lane: its
// owner's for a workflow's lane, any for "".
func (d *Dispatcher) laneCanGo(actorType, lane string) bool {
	if lane == "" {
		return d.hasCredit(actorType)
	}
	p := d.poolByAddr(actorType, lane)
	return p != nil && p.credit > 0
}

// drainLanes offers the triggers parked in lanes while a slot they can take
// is free: by priority level across the lanes, and round robin between the
// lanes within a level and across drains. Workflow turns whose owner offers
// no slots are handed to regular routing.
func (d *Dispatcher) drainLanes(actorType string, q *queue, lanes []string) {
	var requeue []string
	typeFull := false
	offer := func(req *loops.TriggerRequest) bool {
		if typeFull {
			return false
		}
		out, full, _ := d.tryDispatch(req)
		if out == declined {
			// Removed below rather than here, so its name is not charged a
			// dispatch.
			requeue = append(requeue, instanceKey(actorType, req.Job.GetMetadata().GetTarget().GetActor().GetId()))
			return false
		}
		if out == sent {
			d.backlog.add(req, -1)
		}
		// Every trigger needs the actor type gate, so once it is full none
		// can go.
		typeFull = full == actorType
		return out == sent
	}
	for li := 0; li < numLevels && !typeFull; li++ {
		// A dispatch only takes slots and gates, so a lane that could send
		// nothing at this level is not offered again at it.
		open := q.startAfter(li, lanes)
		for len(open) > 0 && !typeFull {
			open = slices.DeleteFunc(open, func(lane string) bool {
				if typeFull || !d.laneCanGo(actorType, lane) || !q.tryDispatchOne(lane, li, offer) {
					return true
				}
				q.served[li] = servedLane{lane: lane, set: true}
				return false
			})
		}
	}
	for _, inst := range requeue {
		for _, req := range q.removeInstance(inst) {
			d.backlog.add(req, -1)
			d.opts.Requeue(req)
		}
	}
}
