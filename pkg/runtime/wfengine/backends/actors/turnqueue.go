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

package actors

import (
	"context"
	"slices"
	"sync"

	"github.com/dapr/dapr/pkg/config"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/backend"
)

// oneTurn is what one turn at weight 1 charges its name.
const oneTurn = 1000000

// turnQueue orders the turns waiting for a workflow slot: by level, then by
// name in proportion to weight, then by arrival.
type turnQueue struct {
	lock   sync.Mutex
	levels []*turnLevel
	seq    uint64
	// added is closed and replaced when a turn is added.
	added chan struct{}
}

// turnLevel is the names at one level. A name that arrives starts no lower
// than startAt, so it gets no credit for time it was not waiting.
type turnLevel struct {
	names   map[string]*turnName
	startAt uint64
}

type turnName struct {
	charged uint64
	seq     uint64
	turns   []*waitingTurn
}

type waitingTurn struct {
	wi     *backend.WorkflowWorkItem
	weight uint64
	taken  chan struct{}
}

func newTurnQueue() *turnQueue {
	q := &turnQueue{added: make(chan struct{})}
	for range config.PriorityLevels {
		q.levels = append(q.levels, &turnLevel{names: make(map[string]*turnName)})
	}
	return q
}

// wait queues wi and blocks until the engine takes it, or ctx ends first.
func (q *turnQueue) wait(ctx context.Context, wi *backend.WorkflowWorkItem) error {
	tp, _ := wi.Properties[todo.TurnPriorityProperty].(todo.TurnPriority)
	level := slices.Index(config.PriorityLevels, tp.Level)
	if level < 0 {
		level = slices.Index(config.PriorityLevels, config.PriorityLevelNormal)
	}
	t := &waitingTurn{wi: wi, weight: max(uint64(tp.Weight), 1), taken: make(chan struct{})}

	q.lock.Lock()
	lv := q.levels[level]
	n, ok := lv.names[tp.Name]
	if !ok {
		q.seq++
		n = &turnName{seq: q.seq}
		lv.names[tp.Name] = n
	}
	if len(n.turns) == 0 {
		n.charged = max(n.charged, lv.startAt)
	}
	n.turns = append(n.turns, t)
	close(q.added)
	q.added = make(chan struct{})
	q.lock.Unlock()
	log.Debugf("%s: turn queued for a workflow slot", wi.InstanceID)

	select {
	case <-t.taken:
		return nil
	case <-ctx.Done():
		q.lock.Lock()
		defer q.lock.Unlock()
		select {
		case <-t.taken:
			// Taken as ctx ended: the engine abandons it, as its Context ended.
			return nil
		default:
		}
		n.turns = slices.DeleteFunc(n.turns, func(w *waitingTurn) bool { return w == t })
		if len(n.turns) == 0 {
			n.turns = nil
		}
		lv.forget(tp.Name, n)
		return ctx.Err()
	}
}

// next blocks until a turn is waiting, and takes the one to run next.
func (q *turnQueue) next(ctx context.Context) (*backend.WorkflowWorkItem, error) {
	for {
		q.lock.Lock()
		if t := q.take(); t != nil {
			q.lock.Unlock()
			return t.wi, nil
		}
		added := q.added
		q.lock.Unlock()

		select {
		case <-added:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// take removes and returns the turn to run next, or nil when none waits.
func (q *turnQueue) take() *waitingTurn {
	for _, lv := range q.levels {
		var (
			best     *turnName
			bestName string
		)
		for name, n := range lv.names {
			if len(n.turns) == 0 {
				lv.forget(name, n)
				continue
			}
			if best == nil || n.charged < best.charged || (n.charged == best.charged && n.seq < best.seq) {
				best, bestName = n, name
			}
		}
		if best == nil {
			continue
		}
		t := best.turns[0]
		best.turns[0] = nil
		best.turns = best.turns[1:]
		if len(best.turns) == 0 {
			best.turns = nil
		}
		lv.startAt = max(lv.startAt, best.charged)
		best.charged += oneTurn / t.weight
		lv.forget(bestName, best)
		close(t.taken)
		return t
	}
	return nil
}

// forget drops a name with nothing waiting once it is not ahead of startAt.
func (lv *turnLevel) forget(name string, n *turnName) {
	if len(n.turns) == 0 && n.charged <= lv.startAt {
		delete(lv.names, name)
	}
}
