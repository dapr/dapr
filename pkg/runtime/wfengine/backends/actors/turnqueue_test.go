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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/backend"
)

func turnItem(id, name, level string, weight uint32) *backend.WorkflowWorkItem {
	return &backend.WorkflowWorkItem{
		InstanceID: api.InstanceID(id),
		Properties: map[string]any{
			todo.TurnPriorityProperty: todo.TurnPriority{Name: name, Level: level, Weight: weight},
		},
	}
}

// queueTurns queues each item and waits until all of them are waiting.
func queueTurns(t *testing.T, q *turnQueue, items ...*backend.WorkflowWorkItem) {
	t.Helper()
	for _, wi := range items {
		go func() { assert.NoError(t, q.wait(t.Context(), wi)) }()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			q.lock.Lock()
			defer q.lock.Unlock()
			found := false
			for _, lv := range q.levels {
				for _, n := range lv.names {
					for _, w := range n.turns {
						found = found || w.wi == wi
					}
				}
			}
			assert.True(c, found)
		}, time.Second*5, time.Millisecond)
	}
}

func takeIDs(t *testing.T, q *turnQueue, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for range n {
		wi, err := q.next(t.Context())
		require.NoError(t, err)
		ids = append(ids, string(wi.InstanceID))
	}
	return ids
}

func TestTurnQueue(t *testing.T) {
	t.Parallel()

	t.Run("a higher level goes first", func(t *testing.T) {
		t.Parallel()
		q := newTurnQueue()
		queueTurns(t, q,
			turnItem("low", "a", "low", 1),
			turnItem("normal", "a", "", 1),
			turnItem("critical", "b", "critical", 1),
		)
		assert.Equal(t, []string{"critical", "normal", "low"}, takeIDs(t, q, 3))
	})

	t.Run("names share turns by weight", func(t *testing.T) {
		t.Parallel()
		q := newTurnQueue()
		queueTurns(t, q,
			turnItem("a-1", "a", "normal", 3),
			turnItem("a-2", "a", "normal", 3),
			turnItem("a-3", "a", "normal", 3),
			turnItem("a-4", "a", "normal", 3),
			turnItem("b-1", "b", "normal", 1),
			turnItem("b-2", "b", "normal", 1),
		)
		assert.Equal(t, []string{"a-1", "b-1", "a-2", "a-3", "a-4", "b-2"}, takeIDs(t, q, 6))
	})

	t.Run("one name goes in arrival order", func(t *testing.T) {
		t.Parallel()
		q := newTurnQueue()
		queueTurns(t, q,
			turnItem("first", "a", "normal", 1),
			turnItem("second", "a", "normal", 1),
			turnItem("third", "a", "normal", 1),
		)
		assert.Equal(t, []string{"first", "second", "third"}, takeIDs(t, q, 3))
	})

	t.Run("a name that comes back gets no credit for the time it was away", func(t *testing.T) {
		t.Parallel()
		q := newTurnQueue()
		queueTurns(t, q,
			turnItem("a-1", "a", "normal", 1),
			turnItem("b-1", "b", "normal", 1),
			turnItem("b-2", "b", "normal", 1),
			turnItem("b-3", "b", "normal", 1),
			turnItem("b-4", "b", "normal", 1),
			turnItem("b-5", "b", "normal", 1),
		)
		assert.Equal(t, []string{"a-1", "b-1", "b-2", "b-3", "b-4", "b-5"}, takeIDs(t, q, 6))

		queueTurns(t, q,
			turnItem("a-2", "a", "normal", 1),
			turnItem("a-3", "a", "normal", 1),
			turnItem("a-4", "a", "normal", 1),
			turnItem("b-6", "b", "normal", 1),
			turnItem("b-7", "b", "normal", 1),
		)
		assert.Equal(t, []string{"a-2", "b-6", "a-3", "b-7", "a-4"}, takeIDs(t, q, 5))
	})

	t.Run("a turn whose wait ends leaves the queue", func(t *testing.T) {
		t.Parallel()
		q := newTurnQueue()
		ctx, cancel := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() { errCh <- q.wait(ctx, turnItem("gone", "a", "critical", 1)) }()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			q.lock.Lock()
			defer q.lock.Unlock()
			assert.Len(c, q.levels[0].names, 1)
		}, time.Second*5, time.Millisecond)
		cancel()
		require.ErrorIs(t, <-errCh, context.Canceled)

		queueTurns(t, q, turnItem("stays", "a", "low", 1))
		assert.Equal(t, []string{"stays"}, takeIDs(t, q, 1))
	})

	t.Run("a name kept after it drains holds no taken turns", func(t *testing.T) {
		t.Parallel()
		q := newTurnQueue()
		queueTurns(t, q,
			turnItem("a-1", "a", "", 1),
			turnItem("b-1", "b", "", 1),
		)
		assert.Equal(t, []string{"a-1"}, takeIDs(t, q, 1))

		q.lock.Lock()
		n, ok := q.levels[2].names["a"]
		q.lock.Unlock()
		require.True(t, ok, "a is ahead of startAt, so it is kept")
		assert.Nil(t, n.turns)
		assert.Equal(t, []string{"b-1"}, takeIDs(t, q, 1))
	})

	t.Run("idle names are dropped once others pass them", func(t *testing.T) {
		t.Parallel()
		q := newTurnQueue()
		for i := range 1000 {
			name := fmt.Sprintf("n-%d", i)
			queueTurns(t, q, turnItem(name, name, "", 1))
			takeIDs(t, q, 1)
		}
		for i := range 50 {
			queueTurns(t, q, turnItem(fmt.Sprintf("busy-%d", i), "busy", "", 1))
			takeIDs(t, q, 1)
		}

		q.lock.Lock()
		defer q.lock.Unlock()
		assert.Len(t, q.levels[2].names, 1)
	})

	t.Run("next waits for a turn", func(t *testing.T) {
		t.Parallel()
		q := newTurnQueue()
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond*50)
		defer cancel()
		_, err := q.next(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}
