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

package globalmaxconcurrent

import (
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/durabletask-go/task"
)

// inside counts the workflow instances, or activity tasks, whose function has
// been called, by a key of each, and holds each call until its key is
// released.
//
// daprd may call a workflow or activity function again for the same instance
// or task, as when it cancels the call to apply a new placement table, while
// the first call still blocks in this worker. The concurrency limits count
// the instance or task once, and so does inside; releasing its key ends both
// calls.
type inside struct {
	lock     sync.Mutex
	held     map[string]chan struct{}
	released map[string]struct{}
	all      chan struct{}
	allOnce  sync.Once
}

func newInside() *inside {
	return &inside{
		held:     make(map[string]chan struct{}),
		released: make(map[string]struct{}),
		all:      make(chan struct{}),
	}
}

// enter records key as inside and blocks until key, or all keys, are
// released.
func (i *inside) enter(key string) {
	i.lock.Lock()
	ch, ok := i.held[key]
	if !ok {
		ch = make(chan struct{})
		i.held[key] = ch
	}
	i.lock.Unlock()

	select {
	case <-ch:
	case <-i.all:
	}
}

// count returns how many keys have entered.
func (i *inside) count() int {
	i.lock.Lock()
	defer i.lock.Unlock()
	return len(i.held)
}

// releaseOne releases one key which has entered and is not released yet.
func (i *inside) releaseOne(t *testing.T) {
	t.Helper()

	i.lock.Lock()
	defer i.lock.Unlock()
	for key, ch := range i.held {
		if _, ok := i.released[key]; !ok {
			i.released[key] = struct{}{}
			close(ch)
			return
		}
	}
	require.Fail(t, "no key left to release")
}

// releaseAll releases every key, including those yet to enter.
func (i *inside) releaseAll() {
	i.allOnce.Do(func() { close(i.all) })
}

// activityKey returns the key of the activity the workflow calls as its call
// of the given index: the same in every turn of the workflow.
func activityKey(ctx *task.WorkflowContext, call int) string {
	return string(ctx.ID) + "/" + strconv.Itoa(call)
}

// enterActivity returns an activity which enters in with the key it gets as
// its input.
func enterActivity(in *inside) task.Activity {
	return func(ctx task.ActivityContext) (any, error) {
		var key string
		if err := ctx.GetInput(&key); err != nil {
			return nil, err
		}
		in.enter(key)
		return nil, nil
	}
}
