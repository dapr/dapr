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
	"strconv"
	"time"

	"github.com/diagridio/go-etcd-cron/api"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
)

// pool is one sidecar's pull capacity for one actor type on this scheduler:
// its live streams in connection order, each with its unused granted slots.
type pool struct {
	sidecar string
	streams []*grants
}

// grants is the slots a sidecar granted on one stream for one actor type,
// and the demand last sent on that stream.
type grants struct {
	idx    uint64
	credit uint32
	told   *schedulerv1pb.PullDemand
}

// spend uses one granted slot. The sidecar counts a granted delivery off the
// demand it was told, so the next flush tells it again when as many wait as
// before the delivery. Demands and deliveries go on the stream in order, so
// both sides count the same.
func (g *grants) spend() {
	g.credit--
	told := &schedulerv1pb.PullDemand{}
	if w := g.told.GetWaiting(); w > 1 {
		told.Waiting = w - 1
		told.Level = g.told.GetLevel()
	}
	g.told = told
}

// sidecar is a sidecar's state on this scheduler: its live stream count and
// the pull triggers dispatched to it that are not yet resolved.
type sidecar struct {
	streams int
	flights map[string]*flight
}

// sidecarID identifies the sidecar behind a stream by its app ID and actor
// address, so its several streams to a scheduler share pull state and another
// app cannot claim them by reporting the same address. A stream without an
// actor address is its own sidecar.
func sidecarID(streamIDx uint64, appID, actorAddress string) string {
	if actorAddress != "" {
		return appID + "/" + actorAddress
	}
	return "idx:" + strconv.FormatUint(streamIDx, 10)
}

func (d *Dispatcher) sidecarFor(id string) *sidecar {
	sc, ok := d.sidecars[id]
	if !ok {
		sc = &sidecar{flights: make(map[string]*flight)}
		d.sidecars[id] = sc
	}
	return sc
}

func (d *Dispatcher) maybeDropSidecar(id string) {
	if sc, ok := d.sidecars[id]; ok && sc.streams == 0 && len(sc.flights) == 0 {
		delete(d.sidecars, id)
	}
}

// AddStream records a new stream's sidecar, the actor types it grants pull
// slots for, and the pull reminders it reports as running.
func (d *Dispatcher) AddStream(streamIDx uint64, req *schedulerv1pb.WatchJobsRequestInitial) {
	id := sidecarID(streamIDx, req.GetAppId(), req.GetActorAddress())
	d.streams[streamIDx] = id
	sc := d.sidecarFor(id)
	sc.streams++

	// Pools first: a claim the listing below drops is routed again to them.
	for _, actorType := range req.GetPullActorTypes() {
		// A sidecar can list a type before its workflow actor types are
		// registered. It is eligible once it hosts the type (the stream
		// reconnects when those change).
		if !slices.Contains(req.GetActorTypes(), actorType) {
			continue
		}
		p := d.poolOf(actorType, id)
		if p == nil {
			p = &pool{sidecar: id}
			d.pools[actorType] = append(d.pools[actorType], p)
		} else if p.has(streamIDx) {
			continue
		}
		p.streams = append(p.streams, &grants{idx: streamIDx, told: &schedulerv1pb.PullDemand{}})
		d.markDirty(actorType)
		log.Debugf("Stream %d of sidecar %s grants pull slots for actor type %s (%d eligible sidecars)", streamIDx, id, actorType, len(d.pools[actorType]))
	}

	// The reminders listed as running, with their actor types.
	listed := make(map[string]string, len(req.GetInflightReminders()))
	for _, r := range req.GetInflightReminders() {
		listed[refKey(req.GetNamespace(), r)] = r.GetActorType()
	}
	for _, f := range sc.flights {
		if _, ok := listed[f.key]; ok {
			f.confirmed = true
			f.stopTimer()
			delete(listed, f.key)
			continue
		}
		// The sidecar's latest listing decides, even before the stream that
		// delivered it is seen closing.
		f.confirmed = false
		if f.orphaned {
			d.startTimer(f)
		}
	}
	// The sidecar's latest listing replaces its running claims.
	d.dropClaims(id, listed)
	for key, actorType := range listed {
		if _, ok := d.claims[key]; ok {
			continue
		}
		c := &claim{sidecar: id}
		d.claims[key] = c
		// The cron may have fired it before this sidecar reconnected.
		if q := d.pending[actorType]; q != nil {
			if c.req = q.remove(key); c.req != nil {
				d.backlog.add(c.req, -1)
				d.markDirty(actorType)
			}
		}
	}
}

// CloseStream removes a closed stream from the pull pools, with the slots
// granted on it: the sidecar frees them itself. When it was the sidecar's
// last stream, its orphaned flights start their reattach timers.
func (d *Dispatcher) CloseStream(streamIDx uint64) {
	for actorType, pools := range d.pools {
		pools = slices.DeleteFunc(pools, func(p *pool) bool {
			p.streams = slices.DeleteFunc(p.streams, func(g *grants) bool { return g.idx == streamIDx })
			return len(p.streams) == 0
		})
		if len(pools) == 0 {
			delete(d.pools, actorType)
		} else {
			d.pools[actorType] = pools
		}
	}

	id, ok := d.streams[streamIDx]
	if !ok {
		return
	}
	delete(d.streams, streamIDx)
	sc := d.sidecars[id]
	sc.streams--
	if sc.streams == 0 {
		d.dropClaims(id, nil)
		for _, f := range sc.flights {
			if f.orphaned {
				d.startTimer(f)
			}
		}
	}
	d.maybeDropSidecar(id)
}

// HandleGrant adds a stream's granted slots and drains parked triggers into
// them. Leftover slots go back with the next demand.
func (d *Dispatcher) HandleGrant(e *loops.PullGrant) {
	// A grant from a stream that has since closed was freed by its sidecar.
	g := d.grantsOf(e.ActorType, e.StreamIDx)
	if g == nil || e.Count == 0 {
		return
	}
	g.credit += e.Count
	d.markDirty(e.ActorType)
	d.Drain()
}

func (p *pool) has(idx uint64) bool {
	return slices.ContainsFunc(p.streams, func(g *grants) bool { return g.idx == idx })
}

func (d *Dispatcher) grantsOf(actorType string, idx uint64) *grants {
	for _, p := range d.pools[actorType] {
		for _, g := range p.streams {
			if g.idx == idx {
				return g
			}
		}
	}
	return nil
}

// HandleResult resolves a pull reminder whose result the sidecar sent by
// reference because the stream that delivered it closed.
func (d *Dispatcher) HandleResult(e *loops.PullResult) {
	// Not looked up by stream: the stream may already have closed, and its
	// sidecar still holds the flight.
	id := sidecarID(e.StreamIDx, e.AppID, e.ActorAddress)
	key := refKey(e.Namespace, e.Reminder)
	var f *flight
	if sc, ok := d.sidecars[id]; ok {
		f = sc.flights[key]
	}
	if f == nil {
		if c, ok := d.claims[key]; ok && c.sidecar == id {
			d.claimResult(key, c, e)
			return
		}
		log.Debugf("Dropping result for unknown pull reminder %s from sidecar %s", key, id)
		return
	}
	if e.Status == schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS {
		f.req.ResultFn(api.TriggerResponseResult_SUCCESS)
	} else {
		f.req.ResultFn(api.TriggerResponseResult_FAILED)
	}
}

// claimResult applies a result the sidecar sent for a reminder it claimed. It
// resolves the held trigger, or is kept for when the cron fires the reminder
// again.
func (d *Dispatcher) claimResult(key string, c *claim, e *loops.PullResult) {
	switch {
	case c.req != nil:
		d.resolveClaim(key, c, c.req, e.Status)
	case c.timer == nil:
		c.status = &e.Status
		c.timer = time.AfterFunc(d.grace, func() {
			d.opts.Loop.Enqueue(&loops.ConnRun{Fn: func() {
				if d.claims[key] == c {
					d.dropClaim(key, c)
				}
			}})
		})
	}
}

// dropClaims forgets the reminders sidecar id claimed as running, except
// those in keep, and routes their held triggers again. A claim holding the
// sidecar's result is kept until its timer.
func (d *Dispatcher) dropClaims(id string, keep map[string]string) {
	var held []*loops.TriggerRequest
	for key, c := range d.claims {
		if _, ok := keep[key]; ok || c.sidecar != id || c.status != nil {
			continue
		}
		delete(d.claims, key)
		if c.req != nil {
			held = append(held, c.req)
		}
	}
	for _, req := range held {
		d.opts.Requeue(req)
	}
}
