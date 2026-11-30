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
	"sync"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
)

// Pull is the sidecar's pull dispatch state, shared by all of its scheduler
// streams and kept across stream reconnects. It runs the pull reminders
// delivered to this sidecar under its own context, so they keep running when
// the stream that delivered them closes, and returns each result to a live
// stream of the scheduler that delivered it: by id on the delivering stream,
// or by reference on another. A reconnecting stream lists the reminders it
// holds so the scheduler waits for them instead of delivering them again.
// Pull also picks, per scheduler, the one stream that reports free slots.
type Pull struct {
	ctx context.Context

	lock    sync.Mutex
	jobs    map[pullJobKey]*pullJob
	streams map[string][]*streamer
	changed chan struct{}
	// retained holds the schedulers whose results are kept for a stream to
	// take; nil until the first Retain keeps every scheduler's.
	retained map[string]bool
	// slots counts the workflow turns held across streams and clusters.
	slots *workflowSlots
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
	// result is set when the reminder finished while no stream to its
	// scheduler was connected.
	result *pullResult
}

// pullResult is a delivery's status and, when redirected, the owner's address.
type pullResult struct {
	status schedulerv1pb.WatchJobsRequestResultStatus
	owner  string
}

func (r pullResult) message() *schedulerv1pb.WatchJobsRequestResult {
	m := &schedulerv1pb.WatchJobsRequestResult{Status: r.status}
	if r.owner != "" {
		m.ActorOwner = &r.owner
	}
	return m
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

func (p *Pull) workflowSlots(capa int32) *workflowSlots {
	p.lock.Lock()
	defer p.lock.Unlock()
	// A Configuration change restarts the runtime (SIGHUP), which makes a
	// new Pull, so the cap never changes on this one.
	if p.slots == nil {
		p.slots = newWorkflowSlots(capa)
	}
	return p.slots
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

func (p *Pull) detach(s *streamer) {
	p.lock.Lock()
	defer p.lock.Unlock()
	n := len(p.streams[s.addr])
	p.streams[s.addr] = slices.DeleteFunc(p.streams[s.addr], func(o *streamer) bool { return o == s })
	if len(p.streams[s.addr]) == 0 {
		delete(p.streams, s.addr)
	}
	if n != len(p.streams[s.addr]) {
		p.signalLocked()
	}
}

func (p *Pull) signalLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// reporter reports whether s is the stream that reports free slots to its
// scheduler, and returns a channel closed when that may change.
func (p *Pull) reporter(s *streamer) (bool, <-chan struct{}) {
	p.lock.Lock()
	defer p.lock.Unlock()
	streams := p.streams[s.addr]
	return len(streams) > 0 && streams[0] == s, p.changed
}

// run executes the pull reminder delivered on s as id under the Pull's
// context and returns its result to the scheduler that delivered it.
func (p *Pull) run(s *streamer, id uint64, actor *schedulerv1pb.TargetActorReminder, name string, fn func(context.Context) pullResult) {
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
		res := fn(p.ctx)
		if p.ctx.Err() != nil {
			// Cut short by shutdown: like a push job, it reports nothing,
			// and the scheduler delivers it again after the reattach window.
			p.remove(job)
			return
		}
		p.finish(job, res)
	}()
}

// finish sends job's result to a live stream of its scheduler, or keeps it
// until one connects.
func (p *Pull) finish(job *pullJob, res pullResult) {
	for {
		p.lock.Lock()
		current := p.jobs[job.key] == job
		streams := p.streams[job.key.addr]
		var target *streamer
		result := res.message()
		switch {
		case slices.Contains(streams, job.s):
			target = job.s
			result.Id = job.id
		case current && len(streams) > 0:
			target = streams[0]
			result.Reminder = job.ref()
		case current && (p.retained == nil || p.retained[job.key.addr]):
			job.result = &res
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
		p.detach(target)
	}
}

// flush sends s the results of reminders of its scheduler that finished
// while no stream to it was connected.
func (p *Pull) flush(s *streamer) bool {
	type held struct {
		job *pullJob
		res pullResult
	}
	// Taken under the lock, so the other streams to the same scheduler,
	// flushing at the same time, do not send them too.
	p.lock.Lock()
	var pending []held
	for _, job := range p.jobs {
		if job.key.addr == s.addr && job.result != nil {
			pending = append(pending, held{job: job, res: *job.result})
			job.result = nil
		}
	}
	p.lock.Unlock()

	for i, h := range pending {
		result := h.res.message()
		result.Reminder = h.job.ref()
		if !s.send(&schedulerv1pb.WatchJobsRequest{
			WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Result{Result: result},
		}) {
			// Held again for the next stream to this scheduler.
			p.lock.Lock()
			for _, r := range pending[i:] {
				if p.jobs[r.job.key] == r.job {
					r.job.result = &r.res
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
		if job.result != nil && !p.retained[key.addr] {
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
