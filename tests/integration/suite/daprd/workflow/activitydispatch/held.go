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

package activitydispatch

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

// held registers activities that record their name when they start and then
// wait: each send on release lets one running activity finish, and closing
// it lets them all. Its workflow "call" calls one activity a number of times
// at once.
type held struct {
	release chan struct{}

	lock    sync.Mutex
	started []string
}

func newHeld(t *testing.T, reg *task.TaskRegistry, names ...string) *held {
	t.Helper()
	h := &held{release: make(chan struct{})}
	for _, name := range names {
		require.NoError(t, reg.AddActivityN(name, func(task.ActivityContext) (any, error) {
			h.lock.Lock()
			h.started = append(h.started, name)
			h.lock.Unlock()
			<-h.release
			return nil, nil
		}))
	}
	require.NoError(t, reg.AddWorkflowN("call", func(ctx *task.WorkflowContext) (any, error) {
		var input heldCall
		if err := ctx.GetInput(&input); err != nil {
			return nil, err
		}
		tasks := make([]task.Task, input.Count)
		for i := range tasks {
			tasks[i] = ctx.CallActivity(input.Activity)
		}
		for _, tk := range tasks {
			if err := tk.Await(nil); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}))
	return h
}

type heldCall struct {
	Activity string
	Count    int
}

// call starts a workflow calling activity count times.
func (h *held) call(t *testing.T, ctx context.Context, c *client.TaskHubGrpcClient, activity string, count int) api.InstanceID {
	t.Helper()
	id, err := c.ScheduleNewWorkflow(ctx, "call", api.WithInput(heldCall{Activity: activity, Count: count}))
	require.NoError(t, err)
	return id
}

// names are the activities started so far, in order.
func (h *held) names() []string {
	h.lock.Lock()
	defer h.lock.Unlock()
	return slices.Clone(h.started)
}
