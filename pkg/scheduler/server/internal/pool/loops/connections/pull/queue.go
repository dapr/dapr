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
	"cmp"
	"container/heap"
	"maps"
	"slices"
	"strings"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
)

// One dispatch at weight 1 counts oneDispatch, and at weight w it counts
// oneDispatch / w, truncated, an error of at most 0.1%. A level's counts are
// rebased once they reach rebaseAt, a billion billion, long before they could
// overflow.
const (
	MinFairnessWeight = 1
	MaxFairnessWeight = 1000
	oneDispatch       = 1000000
	rebaseAt          = 1000000000000000000
)

// numLevels is the number of priority levels, critical through background.
const numLevels = 5

// queue parks pull triggers of one actor type while no sidecar has a free
// slot, in a lane per owner address: the workflow turns parked for one
// sidecar, and under "" the triggers any sidecar can take. A slot report is
// offered its sidecar's lane and "", so the turns parked for a full sidecar
// cost it nothing. Within a lane: by priority level, then by name in
// proportion to fairness weight, then round robin across workflow instances,
// then arrival order. Names share turns before instances rotate, also for
// triggers with neither field set: a name is one share however many
// instances it has. The bound and eviction span the lanes.
type queue struct {
	max   int
	n     int
	seq   uint64
	lanes map[string]*lane
	// insts holds the flows with triggers of each workflow instance, so an
	// instance moves lanes without a scan.
	insts map[string][]*flow
	// served is the lane served last at each level. The next drain starts
	// after it, so the lanes take turns across drains too.
	served [numLevels]servedLane
}

// servedLane is a lane name and whether one was served yet, as "" is a lane.
type servedLane struct {
	lane string
	set  bool
}

// lane is the triggers parked for one owner address.
type lane struct {
	q      *queue
	owner  string
	levels [numLevels]level
}

// level is the names at one priority level of a lane. startAt is the highest
// count a name had when it was served. A new name starts there, a name that
// could not go is brought up to it, and an empty name is forgotten once it is
// not ahead of it, so a name that leaves and returns keeps only the turns it
// is owed. waiting holds the names with triggers, furthest behind first. idle
// holds the empty names not yet forgotten. evictable holds the arrival order
// of every trigger that can be evicted, and appended lists them oldest first,
// with entries that have since left removed lazily.
type level struct {
	lane      *lane
	names     map[string]*flow
	startAt   uint64
	waiting   waiting
	idle      map[string]*flow
	evictable map[uint64]struct{}
	appended  []slot
}

// slot locates a parked trigger that can be evicted.
type slot struct {
	f    *flow
	inst string
	seq  uint64
}

// flow is the triggers of one name at one level, grouped by workflow
// instance. The name with the lowest dispatches ÷ weight is furthest behind
// its share and is served next. weight is the weight of its newest trigger,
// so a name has one share even while triggers of an older weight are parked.
type flow struct {
	lv                  *level
	name                string
	seq                 uint64
	dispatchesPerWeight uint64
	weight              uint64
	index               int
	groups              map[string][]parked
	ring                []string
	next                int
	n                   int
}

// parked is a waiting trigger and its arrival order. An admitted one was
// refused by a sidecar and is never evicted.
type parked struct {
	req      *loops.TriggerRequest
	seq      uint64
	admitted bool
}

func newQueue(maxLen int) *queue {
	q := &queue{max: maxLen, lanes: make(map[string]*lane), insts: make(map[string][]*flow)}
	q.lane("")
	return q
}

// levelOf is the index of a trigger's priority level. Unset means normal, and
// so does a level this version does not know: ScheduleJob rejects those, but
// a job stored by a newer Scheduler can still carry one after a downgrade.
func levelOf(req *loops.TriggerRequest) int {
	l := req.Job.GetMetadata().GetPriority().GetLevel()
	if l < schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_CRITICAL || l > schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_BACKGROUND {
		l = schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL
	}
	return int(l) - 1
}

// levelNames are the metrics labels of the level indexes.
var levelNames = [numLevels]string{"critical", "high", "normal", "low", "background"}

func levelName(level int) string {
	return levelNames[level]
}

// weightOf is a trigger's fairness weight. Unset means 1, and so does a
// weight above 1000: ScheduleJob rejects those, but a job stored by a newer
// Scheduler can still carry one after a downgrade.
func weightOf(req *loops.TriggerRequest) uint64 {
	w := req.Job.GetMetadata().GetPriority().GetFairnessWeight()
	if w < MinFairnessWeight || w > MaxFairnessWeight {
		return 1
	}
	return uint64(w)
}

// instanceKey is the workflow instance a trigger belongs to. A workflow
// actor ID is the instance ID. An activity actor ID is
// "<instanceID>::<taskID>::<generation>". Any other actor ID is its own key.
func instanceKey(actorType, actorID string) string {
	if isWorkflowType(actorType) {
		return actorID
	}
	if i := strings.LastIndex(actorID, "::"); i >= 0 {
		if j := strings.LastIndex(actorID[:i], "::"); j >= 0 {
			return actorID[:j]
		}
	}
	return actorID
}

func (q *queue) len() int {
	return q.n
}

// lane returns the lane of owner, made if needed.
func (q *queue) lane(owner string) *lane {
	ln, ok := q.lanes[owner]
	if !ok {
		ln = &lane{q: q, owner: owner}
		for i := range ln.levels {
			ln.levels[i].lane = ln
		}
		q.lanes[owner] = ln
	}
	return ln
}

// startAfter returns lanes from the one after the lane served last at level
// li, wrapping round.
func (q *queue) startAfter(li int, lanes []string) []string {
	i := -1
	if q.served[li].set {
		i = slices.Index(lanes, q.served[li].lane)
	}
	if i < 0 {
		return slices.Clone(lanes)
	}
	open := make([]string, 0, len(lanes))
	open = append(open, lanes[i+1:]...)
	return append(open, lanes[:i+1]...)
}

// dropLanes forgets the empty lanes keep does not want, such as those of
// sidecars that left.
func (q *queue) dropLanes(keep func(owner string) bool) {
	for owner, ln := range q.lanes {
		if owner == "" || keep(owner) {
			continue
		}
		empty := true
		for i := range ln.levels {
			empty = empty && ln.levels[i].waiting.Len() == 0
		}
		if empty {
			delete(q.lanes, owner)
		}
	}
}

// enqueue parks req in the lane of owner. Past the bound a trigger is
// refused, unless it is admitted (a sidecar already accepted and refused it)
// or it outranks the lowest level with a trigger that can be evicted, in
// which case the newest such trigger of that level is evicted and returned
// for the caller to resolve.
func (q *queue) enqueue(req *loops.TriggerRequest, owner string, admitted bool) (evicted *loops.TriggerRequest, ok bool) {
	if !admitted && q.n >= q.max {
		if evicted = q.evictBelow(levelOf(req)); evicted == nil {
			return nil, false
		}
	}
	q.seq++
	q.put(owner, parked{req: req, seq: q.seq, admitted: admitted})
	return evicted, true
}

// put parks p, which already has its arrival order, in the lane of owner.
func (q *queue) put(owner string, p parked) {
	meta := p.req.Job.GetMetadata()
	lv := &q.lane(owner).levels[levelOf(p.req)]
	name := meta.GetConcurrencyKey()
	f, ok := lv.names[name]
	if !ok {
		if lv.names == nil {
			lv.names = make(map[string]*flow)
		}
		q.seq++
		f = &flow{lv: lv, name: name, seq: q.seq, dispatchesPerWeight: lv.startAt, index: -1, groups: make(map[string][]parked)}
		lv.names[name] = f
	}
	f.weight = weightOf(p.req)
	inst := instanceKey(meta.GetTarget().GetActor().GetType(), meta.GetTarget().GetActor().GetId())
	if _, ok := f.groups[inst]; !ok {
		f.ring = append(f.ring, inst)
		q.insts[inst] = append(q.insts[inst], f)
	}
	f.groups[inst] = append(f.groups[inst], p)
	if !p.admitted {
		if lv.evictable == nil {
			lv.evictable = make(map[uint64]struct{})
		}
		lv.evictable[p.seq] = struct{}{}
		lv.appended = append(lv.appended, slot{f: f, inst: inst, seq: p.seq})
	}
	if f.n == 0 {
		delete(lv.idle, name)
		heap.Push(&lv.waiting, f)
	}
	f.n++
	q.n++
}

// lowestEvictable is the index of the lowest level with a trigger that is not
// admitted, or -1 when none has.
func (q *queue) lowestEvictable() int {
	for i := numLevels - 1; i >= 0; i-- {
		for _, ln := range q.lanes {
			if len(ln.levels[i].evictable) > 0 {
				return i
			}
		}
	}
	return -1
}

// evictBelow removes and returns the trigger that arrived last among those
// not admitted at the lowest level ranked under li, in any lane, or nil when
// no such level has one.
func (q *queue) evictBelow(li int) *loops.TriggerRequest {
	for i := numLevels - 1; i > li; i-- {
		var newest *level
		var newestSeq uint64
		for _, ln := range q.lanes {
			lv := &ln.levels[i]
			if seq, ok := lv.newestEvictable(); ok && (newest == nil || seq > newestSeq) {
				newest, newestSeq = lv, seq
			}
		}
		if newest != nil {
			return newest.evictNewest()
		}
	}
	return nil
}

// tryDispatchOne offers the triggers parked at level li of owner's lane to fn
// in serving order until one is accepted, and removes it. The accepted name
// is charged. The names offered before it are brought up to startAt.
func (q *queue) tryDispatchOne(owner string, li int, fn func(*loops.TriggerRequest) bool) bool {
	ln, ok := q.lanes[owner]
	if !ok {
		return false
	}
	lv := &ln.levels[li]
	var skipped []*flow
	for lv.waiting.Len() > 0 {
		f := heap.Pop(&lv.waiting).(*flow)
		if !f.offer(fn) {
			skipped = append(skipped, f)
			continue
		}
		lv.startAt = max(lv.startAt, f.dispatchesPerWeight)
		f.dispatchesPerWeight += oneDispatch / f.weight
		for _, s := range skipped {
			s.dispatchesPerWeight = max(s.dispatchesPerWeight, lv.startAt)
			heap.Push(&lv.waiting, s)
		}
		if f.n > 0 {
			heap.Push(&lv.waiting, f)
		}
		lv.forget()
		if lv.startAt >= rebaseAt {
			lv.rebase()
		}
		return true
	}
	for _, s := range skipped {
		heap.Push(&lv.waiting, s)
	}
	return false
}

// forget drops the empty names that are not ahead of startAt.
func (lv *level) forget() {
	for name, f := range lv.idle {
		if f.dispatchesPerWeight <= lv.startAt {
			delete(lv.idle, name)
			delete(lv.names, name)
		}
	}
}

// rebase subtracts startAt from every name and resets it, which keeps their
// order and keeps the counts from overflowing.
func (lv *level) rebase() {
	for _, f := range lv.names {
		f.dispatchesPerWeight -= min(f.dispatchesPerWeight, lv.startAt)
	}
	lv.startAt = 0
	heap.Init(&lv.waiting)
}

// newestEvictable is the arrival order of the trigger that arrived last at
// this level among those not admitted, dropping the entries that have left.
func (lv *level) newestEvictable() (uint64, bool) {
	for len(lv.appended) > 0 {
		s := lv.appended[len(lv.appended)-1]
		if _, ok := lv.evictable[s.seq]; ok {
			return s.seq, true
		}
		lv.appended = lv.appended[:len(lv.appended)-1]
	}
	return 0, false
}

// evictNewest removes and returns the trigger that arrived last at this
// level among those not admitted.
func (lv *level) evictNewest() *loops.TriggerRequest {
	if _, ok := lv.newestEvictable(); !ok {
		return nil
	}
	s := lv.appended[len(lv.appended)-1]
	lv.appended = lv.appended[:len(lv.appended)-1]
	for i, p := range slices.Backward(s.f.groups[s.inst]) {
		if p.seq == s.seq {
			return s.f.take(s.inst, i)
		}
	}
	return nil
}

// left records that p is no longer parked in f.
func (f *flow) left(p parked) {
	lv := f.lv
	lv.lane.q.n--
	if !p.admitted {
		delete(lv.evictable, p.seq)
		if len(lv.appended) > 2*len(lv.evictable)+64 {
			lv.appended = slices.DeleteFunc(lv.appended, func(s slot) bool {
				_, ok := lv.evictable[s.seq]
				return !ok
			})
		}
	}
	f.n--
	if f.n > 0 {
		return
	}
	if f.index >= 0 {
		heap.Remove(&lv.waiting, f.index)
	}
	if lv.idle == nil {
		lv.idle = make(map[string]*flow)
	}
	lv.idle[f.name] = f
}

// offer offers each instance's head in ring order, starting after the
// instance served last, until fn accepts one.
func (f *flow) offer(fn func(*loops.TriggerRequest) bool) bool {
	for i := range len(f.ring) {
		pos := (f.next + i) % len(f.ring)
		key := f.ring[pos]
		reqs := f.groups[key]
		head := reqs[0]
		if !fn(head.req) {
			continue
		}
		reqs[0] = parked{}
		if len(reqs) == 1 {
			f.dropGroup(pos)
			if len(f.ring) == 0 {
				f.next = 0
			} else {
				f.next = pos % len(f.ring)
			}
		} else {
			f.groups[key] = reqs[1:]
			f.next = (pos + 1) % len(f.ring)
		}
		f.left(head)
		return true
	}
	return false
}

// dropGroup forgets the emptied instance at ring position pos.
func (f *flow) dropGroup(pos int) {
	inst := f.ring[pos]
	delete(f.groups, inst)
	f.ring = slices.Delete(f.ring, pos, pos+1)
	q := f.lv.lane.q
	flows := q.insts[inst]
	i := slices.Index(flows, f)
	flows = slices.Delete(flows, i, i+1)
	if len(flows) == 0 {
		delete(q.insts, inst)
	} else {
		q.insts[inst] = flows
	}
}

// remove takes the parked trigger of the job stored under key out of the
// queue, or returns nil.
func (q *queue) remove(key string) *loops.TriggerRequest {
	for _, ln := range q.lanes {
		for i := range ln.levels {
			for _, f := range ln.levels[i].names {
				for inst, reqs := range f.groups {
					idx := slices.IndexFunc(reqs, func(p parked) bool { return p.req.Job.GetKey() == key })
					if idx < 0 {
						continue
					}
					return f.take(inst, idx)
				}
			}
		}
	}
	return nil
}

// instances lists the workflow instances with parked triggers.
func (q *queue) instances() []string {
	return slices.Collect(maps.Keys(q.insts))
}

// removeInstance takes every parked trigger of instance inst out of the
// queue.
func (q *queue) removeInstance(inst string) []*loops.TriggerRequest {
	var reqs []*loops.TriggerRequest
	for _, f := range slices.Clone(q.insts[inst]) {
		for _, p := range f.takeAll(inst) {
			reqs = append(reqs, p.req)
		}
	}
	return reqs
}

// moveToLane moves every parked trigger of instance inst to the lane of owner. A
// moved trigger counts as newly arrived for eviction and rotation.
func (q *queue) moveToLane(inst, owner string) {
	for _, f := range slices.Clone(q.insts[inst]) {
		if f.lv.lane.owner == owner {
			continue
		}
		for _, p := range f.takeAll(inst) {
			q.seq++
			p.seq = q.seq
			q.put(owner, p)
		}
	}
}

// take removes the trigger at idx of instance inst and returns it.
func (f *flow) take(inst string, idx int) *loops.TriggerRequest {
	reqs := f.groups[inst]
	if len(reqs) == 1 {
		return f.takeAll(inst)[0].req
	}
	p := reqs[idx]
	f.groups[inst] = slices.Delete(reqs, idx, idx+1)
	f.left(p)
	return p.req
}

// takeAll removes every trigger of instance inst and returns them in arrival
// order.
func (f *flow) takeAll(inst string) []parked {
	reqs := f.groups[inst]
	pos := slices.Index(f.ring, inst)
	f.dropGroup(pos)
	if f.next > pos {
		f.next--
	}
	if f.next >= len(f.ring) {
		f.next = 0
	}
	for _, p := range reqs {
		f.left(p)
	}
	return reqs
}

// drainAll removes every parked trigger, passing each to fn in serving order.
func (q *queue) drainAll(fn func(*loops.TriggerRequest)) {
	for i := range numLevels {
		for _, owner := range slices.Sorted(maps.Keys(q.lanes)) {
			lv := &q.lanes[owner].levels[i]
			order := slices.Clone(lv.waiting)
			slices.SortFunc(order, func(a, b *flow) int {
				return cmp.Or(cmp.Compare(a.dispatchesPerWeight, b.dispatchesPerWeight), cmp.Compare(a.seq, b.seq))
			})
			for _, f := range order {
				for _, inst := range f.ring {
					for _, p := range f.groups[inst] {
						fn(p.req)
					}
				}
			}
			*lv = level{lane: lv.lane, startAt: lv.startAt}
		}
	}
	clear(q.insts)
	q.n = 0
}
