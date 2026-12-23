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

// Package inside counts and holds the workflow instances, or activity tasks,
// whose function has been called, for tests of concurrency limits.
package inside

import (
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/durabletask-go/task"
)

// Calls counts the workflow instances, or activity tasks, whose function has
// been called, by a key of each, and holds each call until its key is
// released.
//
// daprd may call a workflow or activity function again for the same instance
// or task, as when it cancels the call to apply a new placement table, while
// the first call still blocks in this worker. The concurrency limits count
// the instance or task once, and so does Calls; releasing its key ends both
// calls.
type Calls struct {
	lock     sync.Mutex
	held     map[string]chan struct{}
	released map[string]struct{}
	all      chan struct{}
	allOnce  sync.Once
}

func New() *Calls {
	return &Calls{
		held:     make(map[string]chan struct{}),
		released: make(map[string]struct{}),
		all:      make(chan struct{}),
	}
}

// Enter records key as inside and blocks until key, or all keys, are
// released.
func (c *Calls) Enter(key string) {
	c.lock.Lock()
	ch, ok := c.held[key]
	if !ok {
		ch = make(chan struct{})
		c.held[key] = ch
	}
	c.lock.Unlock()

	select {
	case <-ch:
	case <-c.all:
	}
}

// Count returns how many keys have entered.
func (c *Calls) Count() int {
	c.lock.Lock()
	defer c.lock.Unlock()
	return len(c.held)
}

// ReleaseOne releases one key which has entered and is not released yet.
func (c *Calls) ReleaseOne(t *testing.T) {
	t.Helper()

	c.lock.Lock()
	defer c.lock.Unlock()
	for key, ch := range c.held {
		if _, ok := c.released[key]; !ok {
			c.released[key] = struct{}{}
			close(ch)
			return
		}
	}
	require.Fail(t, "no key left to release")
}

// ReleaseAll releases every key, including those yet to enter.
func (c *Calls) ReleaseAll() {
	c.allOnce.Do(func() { close(c.all) })
}

// Activity returns an activity which enters c with the key it gets as its
// input.
func (c *Calls) Activity() task.Activity {
	return func(ctx task.ActivityContext) (any, error) {
		var key string
		if err := ctx.GetInput(&key); err != nil {
			return nil, err
		}
		c.Enter(key)
		return nil, nil
	}
}

// ActivityKey returns the key of the activity the workflow calls as its call
// of the given index: the same in every turn of the workflow.
func ActivityKey(ctx *task.WorkflowContext, call int) string {
	return string(ctx.ID) + "/" + strconv.Itoa(call)
}
