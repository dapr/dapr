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
	"google.golang.org/protobuf/proto"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
)

// markDirty queues a flush behind the events already on the loop, so a burst
// of parked triggers sends one demand per stream.
func (d *Dispatcher) markDirty(actorType string) {
	d.dirty[actorType] = true
	if d.flushing {
		return
	}
	d.flushing = true
	d.opts.Loop.Enqueue(&loops.ConnRun{Fn: d.flush})
}

// flush sends each stream of a dirty actor type its new demand and returns
// its unused grants. Every drain that could use them has run by now.
func (d *Dispatcher) flush() {
	d.flushing = false
	for actorType := range d.dirty {
		delete(d.dirty, actorType)
		want := d.demandOf(actorType)
		for _, p := range d.pools[actorType] {
			for _, g := range p.streams {
				if g.credit == 0 && proto.Equal(g.told, want) {
					continue
				}
				streamLoop, ok := d.opts.StreamLoop(g.idx)
				if !ok {
					continue
				}
				msg := &schedulerv1pb.PullDemand{
					ActorType: actorType,
					Waiting:   want.GetWaiting(),
					Level:     want.GetLevel(),
					Returned:  g.credit,
				}
				g.credit = 0
				g.told = want
				streamLoop.Enqueue(&loops.PullDemand{Demand: msg})
			}
		}
	}
}

// demandOf is empty while actorType is blocked on a full gate.
func (d *Dispatcher) demandOf(actorType string) *schedulerv1pb.PullDemand {
	want := &schedulerv1pb.PullDemand{}
	q := d.pending[actorType]
	if q == nil || q.len() == 0 || d.blocked[actorType] {
		return want
	}
	//nolint:gosec // bounded by MaxParked
	want.Waiting = uint32(q.len())
	//nolint:gosec // a level index, 0 to 4
	want.Level = schedulerv1pb.PriorityLevel(q.topLevel() + 1)
	return want
}
