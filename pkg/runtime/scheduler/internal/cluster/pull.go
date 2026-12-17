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

package cluster

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine"
)

// Pull is the sidecar's pull dispatch state, shared by all of its scheduler
// streams and kept across stream reconnects. It runs the pull reminders
// delivered to this sidecar under its own context, so they keep running when
// the stream that delivered them closes, and returns each result to a live
// stream of the scheduler that delivered it: by id on the delivering stream,
// or by reference on another. A reconnecting stream lists the reminders it
// holds so the scheduler waits for them instead of delivering them again.
// Pull also grants the sidecar's free activity slots to the schedulers with
// work waiting, each on the first stream to that scheduler.
type Pull struct {
	ctx context.Context

	lock    sync.Mutex
	jobs    map[pullJobKey]*pullJob
	streams map[string][]*streamer
	changed chan struct{}
	// last is the scheduler granted last, so grants go round the schedulers
	// waiting at the same level in turn.
	last string
	// retained holds the schedulers whose results are kept for a stream to
	// take; nil until the first Retain keeps every scheduler's.
	retained map[string]bool
}

type pullJobKey struct {
	addr, actorType, actorID, name string
}

func (k pullJobKey) reminder() string {
	return k.actorType + "/" + k.actorID + "/" + k.name
}

type pullJob struct {
	key pullJobKey
	s   *streamer
	id  uint64
	// status is set when the reminder finished while no stream to its
	// scheduler was connected.
	status *schedulerv1pb.WatchJobsRequestResultStatus
}

// NewPull returns the pull state of a sidecar. Pull reminders run under ctx.
func NewPull(ctx context.Context) *Pull {
	return &Pull{
		ctx:     ctx,
		jobs:    make(map[pullJobKey]*pullJob),
		streams: make(map[string][]*streamer),
		changed: make(chan struct{}),
	}
}

// refs returns the pull reminders delivered by the scheduler at addr that
// this sidecar still holds.
func (p *Pull) refs(addr string) []*schedulerv1pb.ActorReminderRef {
	p.lock.Lock()
	defer p.lock.Unlock()
	var refs []*schedulerv1pb.ActorReminderRef
	for k := range p.jobs {
		if k.addr == addr {
			refs = append(refs, &schedulerv1pb.ActorReminderRef{ActorType: k.actorType, ActorId: k.actorID, Name: k.name})
		}
	}
	return refs
}

func (p *Pull) attach(s *streamer) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.streams[s.addr] = append(p.streams[s.addr], s)
	p.signalLocked()
}

// detach removes s and returns its unused granted slots for the caller to free.
func (p *Pull) detach(s *streamer) uint32 {
	p.lock.Lock()
	defer p.lock.Unlock()
	freed := s.granted
	s.granted = 0
	s.detached = true
	n := len(p.streams[s.addr])
	p.streams[s.addr] = slices.DeleteFunc(p.streams[s.addr], func(o *streamer) bool { return o == s })
	if len(p.streams[s.addr]) == 0 {
		delete(p.streams, s.addr)
	}
	if n != len(p.streams[s.addr]) {
		p.signalLocked()
	}
	return freed
}

func (p *Pull) signalLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// demand returns the slots the scheduler gave back on s, for the caller to free.
func (p *Pull) demand(s *streamer, d *schedulerv1pb.PullDemand) uint32 {
	p.lock.Lock()
	defer p.lock.Unlock()
	s.demand = d
	returned := min(d.GetReturned(), s.granted)
	s.granted -= returned
	p.signalLocked()
	return returned
}

// pullSlot is the activity slot a granted delivery holds until the activity
// takes it over.
type pullSlot struct {
	taken   atomic.Bool
	release func()
}

func (ps *pullSlot) take() bool {
	return ps.taken.CompareAndSwap(false, true)
}

// free gives the slot back unless the activity took it.
func (ps *pullSlot) free() {
	if ps.take() {
		ps.release()
	}
}

// delivered moves one of the slots granted on s onto a granted delivery, or
// returns nil when the delivery used no grant. The delivered trigger no longer
// waits, so it is counted off the scheduler's last demand, as the scheduler
// does: a wake before its next demand grants nothing for it.
func (p *Pull) delivered(s *streamer, granted bool) *pullSlot {
	if !granted {
		return nil
	}
	p.lock.Lock()
	defer p.lock.Unlock()
	if w := s.demand.GetWaiting(); w > 1 {
		s.demand = &schedulerv1pb.PullDemand{Waiting: w - 1, Level: s.demand.GetLevel()}
	} else {
		s.demand = &schedulerv1pb.PullDemand{}
	}
	if s.granted == 0 {
		return nil
	}
	s.granted--
	return &pullSlot{release: s.wfengine.ReleaseActivitySlot}
}

// levelRank orders the levels highest first. Unspecified is normal.
func levelRank(l schedulerv1pb.PriorityLevel) int {
	if l < schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_CRITICAL || l > schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_BACKGROUND {
		return int(schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	}
	return int(l)
}

// pickLocked returns the first stream of a scheduler waiting for more than it
// was granted, at the highest level, taking the schedulers of a level in turn
// after the one granted last. Nil when none.
func (p *Pull) pickLocked() *streamer {
	best := make([]*streamer, 0, len(p.streams))
	var rank int
	for _, streams := range p.streams {
		s := streams[0]
		if s.demand.GetWaiting() <= s.granted {
			continue
		}
		r := levelRank(s.demand.GetLevel())
		switch {
		case len(best) == 0 || r < rank:
			best, rank = append(best[:0], s), r
		case r == rank:
			best = append(best, s)
		}
	}
	if len(best) == 0 {
		return nil
	}
	slices.SortFunc(best, func(a, b *streamer) int { return strings.Compare(a.addr, b.addr) })
	for _, s := range best {
		if s.addr > p.last {
			return s
		}
	}
	return best[0]
}

// grant hands free activity slots to waiting schedulers until ctx ends. It
// reruns whenever a slot frees, a demand arrives or a stream comes or goes.
func (p *Pull) grant(ctx context.Context, wfe wfengine.Interface, actorType string) error {
	for {
		_, freed := wfe.ActivityFreeSlots()
		p.lock.Lock()
		changed := p.changed
		p.lock.Unlock()

		for {
			p.lock.Lock()
			s := p.pickLocked()
			p.lock.Unlock()
			// Reserving notifies, so it is only done for a stream to grant on.
			if s == nil || !wfe.ReserveActivitySlot() {
				break
			}
			p.lock.Lock()
			if s.detached {
				p.lock.Unlock()
				wfe.ReleaseActivitySlot()
				continue
			}
			s.granted++
			p.last = s.addr
			p.lock.Unlock()
			if !s.send(&schedulerv1pb.WatchJobsRequest{
				WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_PullGrant{
					PullGrant: &schedulerv1pb.PullGrant{ActorType: actorType, Count: 1},
				},
			}) {
				// The stream is closing: its detach wakes this loop again.
				p.lock.Lock()
				if !s.detached {
					s.granted--
					wfe.ReleaseActivitySlot()
				}
				p.lock.Unlock()
				break
			}
		}

		select {
		case <-freed:
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// run executes the pull reminder delivered on s as id under the Pull's
// context and returns its result to the scheduler that delivered it.
func (p *Pull) run(s *streamer, id uint64, actor *schedulerv1pb.TargetActorReminder, name string, fn func(context.Context) schedulerv1pb.WatchJobsRequestResultStatus) {
	job := &pullJob{
		key: pullJobKey{addr: s.addr, actorType: actor.GetType(), actorID: actor.GetId(), name: name},
		s:   s,
		id:  id,
	}
	p.lock.Lock()
	// A reminder the scheduler gave up waiting for and delivered again
	// replaces the earlier delivery here; the activity runtime joins the two.
	p.jobs[job.key] = job
	p.lock.Unlock()

	go func() {
		status := fn(p.ctx)
		if p.ctx.Err() != nil {
			// Cut short by shutdown: like a push job, it reports nothing,
			// and the scheduler delivers it again after the reattach window.
			p.remove(job)
			return
		}
		p.finish(job, status)
	}()
}

// finish sends job's result to a live stream of its scheduler, or keeps it
// until one connects.
func (p *Pull) finish(job *pullJob, status schedulerv1pb.WatchJobsRequestResultStatus) {
	for {
		p.lock.Lock()
		current := p.jobs[job.key] == job
		streams := p.streams[job.key.addr]
		var target *streamer
		result := &schedulerv1pb.WatchJobsRequestResult{Status: status}
		switch {
		case slices.Contains(streams, job.s):
			target = job.s
			result.Id = job.id
		case current && len(streams) > 0:
			target = streams[0]
			result.Reminder = job.ref()
		case current && (p.retained == nil || p.retained[job.key.addr]):
			job.status = &status
		case current:
			log.Infof("Dropping the result of pull reminder %s: scheduler %s is no longer retained, it will deliver the reminder again", job.key.reminder(), job.key.addr)
			delete(p.jobs, job.key)
		}
		p.lock.Unlock()

		if target == nil {
			return
		}
		if target.send(&schedulerv1pb.WatchJobsRequest{
			WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Result{Result: result},
		}) {
			p.remove(job)
			return
		}
		for range p.detach(target) {
			target.wfengine.ReleaseActivitySlot()
		}
	}
}

// flush sends s the results of reminders of its scheduler that finished
// while no stream to it was connected.
func (p *Pull) flush(s *streamer) bool {
	type held struct {
		job    *pullJob
		status schedulerv1pb.WatchJobsRequestResultStatus
	}
	// Taken under the lock, so the other streams to the same scheduler,
	// flushing at the same time, do not send them too.
	p.lock.Lock()
	var pending []held
	for _, job := range p.jobs {
		if job.key.addr == s.addr && job.status != nil {
			pending = append(pending, held{job: job, status: *job.status})
			job.status = nil
		}
	}
	p.lock.Unlock()

	for i, h := range pending {
		if !s.send(&schedulerv1pb.WatchJobsRequest{
			WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Result{Result: &schedulerv1pb.WatchJobsRequestResult{
				Status:   h.status,
				Reminder: h.job.ref(),
			}},
		}) {
			// Held again for the next stream to this scheduler.
			p.lock.Lock()
			for _, r := range pending[i:] {
				if p.jobs[r.job.key] == r.job {
					r.job.status = &r.status
				}
			}
			p.lock.Unlock()
			return false
		}
		p.remove(h.job)
	}
	return true
}

// Retain sets the schedulers whose results are kept for a stream to take.
// Results held for, or finishing later for, any other scheduler are dropped:
// no stream to it will connect to take them.
func (p *Pull) Retain(addrs []string) {
	p.lock.Lock()
	defer p.lock.Unlock()
	p.retained = make(map[string]bool, len(addrs))
	for _, addr := range addrs {
		p.retained[addr] = true
	}
	for key, job := range p.jobs {
		if job.status != nil && !p.retained[key.addr] {
			log.Infof("Dropping the held result of pull reminder %s: scheduler %s left, it will deliver the reminder again", key.reminder(), key.addr)
			delete(p.jobs, key)
		}
	}
}

func (p *Pull) remove(job *pullJob) {
	p.lock.Lock()
	defer p.lock.Unlock()
	if p.jobs[job.key] == job {
		delete(p.jobs, job.key)
	}
}

func (j *pullJob) ref() *schedulerv1pb.ActorReminderRef {
	return &schedulerv1pb.ActorReminderRef{ActorType: j.key.actorType, ActorId: j.key.actorID, Name: j.key.name}
}
