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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend/local"

	"github.com/dapr/dapr/pkg/runtime/wfengine/backends/actors/pendingtracker"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
)

func Test_activityExecutions(t *testing.T) {
	t.Parallel()

	a := newActivityExecutions()
	key := activityExecutionKey("wf1", 3)

	assert.False(t, a.heldFor("wf1", 3))

	release := a.add(key)
	assert.True(t, a.heldFor("wf1", 3))
	assert.False(t, a.heldFor("wf1", 4))
	assert.False(t, a.heldFor("wf2", 3))

	// Overlapping registrations for the same execution key are counted.
	release2 := a.add(key)
	release()
	assert.True(t, a.heldFor("wf1", 3))
	release2()
	assert.False(t, a.heldFor("wf1", 3))

	// The release is idempotent: a delivery and a deregistration both firing
	// must not underflow another registration's count.
	release3 := a.add(key)
	release()
	release2()
	assert.True(t, a.heldFor("wf1", 3))
	release3()
	release3()
	assert.False(t, a.heldFor("wf1", 3))
}

// Test_onActivityCompletionMirrorsHeld verifies the registration mirror the
// stale-claim eviction oracle relies on: an activity work item reads as held
// exactly while its completion registration is outstanding.
func Test_onActivityCompletionMirrorsHeld(t *testing.T) {
	t.Parallel()

	abe := &Actors{
		pendingTasksBackend: pendingtracker.New(local.NewTasksBackend()),
		activityExecs:       newActivityExecutions(),
		durables:            todo.NewDurables(),
	}

	req := &protos.ActivityRequest{
		WorkflowInstance: &protos.WorkflowInstance{InstanceId: "wf1"},
		TaskId:           3,
	}

	var resolved int
	unregister := abe.RegisterActivityResolver("wf1", 3, func() { resolved++ })
	defer unregister()

	delivered := make(chan *protos.ActivityResponse, 2)
	dereg := abe.OnActivityCompletion(req, func(resp *protos.ActivityResponse, err error) {
		delivered <- resp
	})
	assert.True(t, abe.ActivityExecutionHeld("wf1", 3))

	// A delivery reaches the callback, runs the owner's resolve handshake,
	// and does NOT release: the registration stays armed (a stale-token
	// delivery is discarded downstream with the arbiter still waiting), so
	// held-liveness must survive every delivery.
	require.NoError(t, abe.CompleteActivityTask(t.Context(), &protos.ActivityResponse{InstanceId: "wf1", TaskId: 3}))
	assert.True(t, abe.ActivityExecutionHeld("wf1", 3))
	assert.Equal(t, 1, resolved)
	select {
	case resp := <-delivered:
		assert.Equal(t, "wf1", resp.GetInstanceId())
	default:
		t.Fatal("the completion must reach the callback")
	}

	// A redelivery reaches the same registration and still does not release.
	require.NoError(t, abe.CompleteActivityTask(t.Context(), &protos.ActivityResponse{InstanceId: "wf1", TaskId: 3}))
	assert.True(t, abe.ActivityExecutionHeld("wf1", 3))
	assert.Equal(t, 2, resolved)

	// Only the settlement/deregistration closure releases.
	dereg()
	assert.False(t, abe.ActivityExecutionHeld("wf1", 3))
}

func Test_onActivityCompletionConcurrentExecutions(t *testing.T) {
	t.Parallel()

	abe := &Actors{
		pendingTasksBackend: pendingtracker.New(local.NewTasksBackend()),
		activityExecs:       newActivityExecutions(),
		durables:            todo.NewDurables(),
	}
	req := &protos.ActivityRequest{
		WorkflowInstance: &protos.WorkflowInstance{InstanceId: "wf1"},
		TaskId:           3,
	}

	var first, second int
	dereg1 := abe.OnActivityCompletion(req, func(*protos.ActivityResponse, error) { first++ })
	dereg2 := abe.OnActivityCompletion(req, func(*protos.ActivityResponse, error) { second++ })

	require.NoError(t, abe.CompleteActivityTask(t.Context(), &protos.ActivityResponse{InstanceId: "wf1", TaskId: 3, CompletionToken: "t"}))
	assert.Equal(t, 1, first)
	assert.Equal(t, 1, second)

	require.NoError(t, abe.CancelActivityTask(t.Context(), "wf1", 3))
	assert.Equal(t, 2, first)
	assert.Equal(t, 2, second)

	dereg2()
	assert.True(t, abe.ActivityExecutionHeld("wf1", 3))
	dereg1()
	assert.False(t, abe.ActivityExecutionHeld("wf1", 3))
}

func Test_callWithBackoffDoesNotRetryAmbiguousCompletion(t *testing.T) {
	abe := &Actors{}
	var calls int
	err := abe.callWithBackoff(t.Context(), func() error {
		calls++
		return fmt.Errorf("activity task wf1/0: %w", local.ErrAmbiguousCompletion)
	})
	require.ErrorIs(t, err, local.ErrAmbiguousCompletion)
	assert.Equal(t, 1, calls)
}

// Deliveries to one key run one at a time, so that a completion of the key's
// work item while one runs is that delivery's: a second delivery waits, and
// only it is told the engine took its result.
func Test_checkDeliveryOneAtATime(t *testing.T) {
	a := newActivityExecutions()
	key := activityExecutionKey("wf1", 1)
	running := make(chan struct{})
	release := make(chan struct{})
	first := make(chan bool, 1)
	go func() {
		first <- a.checkDelivery(key, func() {
			close(running)
			<-release
		})
	}()
	<-running

	secondStarted := make(chan struct{})
	second := make(chan bool, 1)
	go func() {
		second <- a.checkDelivery(key, func() {
			close(secondStarted)
			a.taken(key)
		})
	}()
	select {
	case <-secondStarted:
		require.FailNow(t, "a second delivery to the key ran during the first")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	assert.False(t, <-first)
	assert.True(t, <-second)
}
