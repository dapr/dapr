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

package fork

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

func TestBuildTimers(t *testing.T) {
	t.Parallel()

	t.Run("a timer that fired before the target is kept, not rerun",
		func(t *testing.T) {
			t.Parallel()
			created, raised, fired, target := timerCreatedEvent(0), raisedEvent(), timerFiredEvent(0), taskScheduledEvent(1)

			forked := build(t, 1, startedEvent(), created, raised, fired, target)

			// Its creation moves to just before the firing, as an activity's
			// scheduling moves to its result.
			assert.Equal(t, []*backend.HistoryEvent{raised, created, fired}, forked.History[1:])
			assert.Equal(t, []int32{target.GetEventId()}, eventIDs(forked.Inbox))
		})

	t.Run("a timer still running at the target is rerun",
		func(t *testing.T) {
			t.Parallel()
			created, target := timerCreatedEvent(0), taskScheduledEvent(1)

			forked := build(t, 1, startedEvent(), created, target)

			assert.Len(t, forked.History, 1)
			assert.Equal(t, []int32{created.GetEventId(), target.GetEventId()}, eventIDs(forked.Inbox))
			assert.Same(t, created, forked.Inbox[0])
		})

	t.Run("a firing with no timer before it stays where it is",
		func(t *testing.T) {
			t.Parallel()
			fired, created, target := timerFiredEvent(0), timerCreatedEvent(0), taskScheduledEvent(1)

			forked := build(t, 1, startedEvent(), fired, created, target)

			assert.Equal(t, []*backend.HistoryEvent{fired}, forked.History[1:])
			assert.Equal(t, []int32{created.GetEventId(), target.GetEventId()}, eventIDs(forked.Inbox))
			assert.Same(t, created, forked.Inbox[0])
		})
}

// Each rerun starts an execution of its own. The SDK derives TaskExecutionIds
// from the instance and execution IDs, so two reruns into the same instance ID
// that copied the source's execution ID would dispatch the same IDs, and the
// second could be handed the first's activity results.
func TestBuildNewExecutionID(t *testing.T) {
	t.Parallel()

	executionID := func(s *state.State) string {
		t.Helper()
		require.NotEmpty(t, s.History)
		es := s.History[0].GetExecutionStarted()
		require.NotNil(t, es)
		return es.GetWorkflowInstance().GetExecutionId().GetValue()
	}

	t.Run("two reruns of an execution get execution IDs of their own",
		func(t *testing.T) {
			t.Parallel()
			started := startedEvent()
			started.GetExecutionStarted().WorkflowInstance = &protos.WorkflowInstance{
				InstanceId:  "abc",
				ExecutionId: wrapperspb.String("exec-1"),
			}
			history := []*backend.HistoryEvent{started, taskScheduledEvent(0)}

			first, second := executionID(build(t, 0, history...)), executionID(build(t, 0, history...))

			assert.NotEmpty(t, first)
			assert.NotEqual(t, "exec-1", first, "a rerun kept its source's execution ID")
			assert.NotEqual(t, first, second, "two reruns share an execution ID")
			assert.Equal(t, "exec-1", started.GetExecutionStarted().GetWorkflowInstance().GetExecutionId().GetValue(), "the fork changed its source's history")
			assert.Equal(t, "abc", started.GetExecutionStarted().GetWorkflowInstance().GetInstanceId())
		})

	t.Run("a rerun of an execution without an execution ID gets one",
		func(t *testing.T) {
			t.Parallel()
			history := []*backend.HistoryEvent{startedEvent(), taskScheduledEvent(0)}

			first, second := executionID(build(t, 0, history...)), executionID(build(t, 0, history...))

			assert.NotEmpty(t, first)
			assert.NotEqual(t, first, second, "two reruns share an execution ID")
		})
}

// Each activity a rerun dispatches again, the target and those the source left
// unfinished, gets a TaskExecutionId of its own. daprd recognises a repeated
// dispatch by it, so two reruns into the same instance ID that copied the
// source's would have the second follow the first's finished call.
func TestBuildNewTaskExecutionIDs(t *testing.T) {
	t.Parallel()

	scheduled := func(id int32) *backend.HistoryEvent {
		e := taskScheduledEvent(id)
		e.GetTaskScheduled().TaskExecutionId = fmt.Sprintf("source-%d", id)
		return e
	}
	completed := &protos.HistoryEvent{EventId: -1, EventType: &protos.HistoryEvent_TaskCompleted{
		TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 0, TaskExecutionId: "source-0"},
	}}
	done, unfinished, target := scheduled(0), scheduled(1), scheduled(2)
	history := []*backend.HistoryEvent{startedEvent(), done, completed, unfinished, target}

	inboxIDs := func(s *state.State) map[int32]string {
		t.Helper()
		ids := make(map[int32]string)
		for _, e := range s.Inbox {
			require.NotNil(t, e.GetTaskScheduled())
			ids[e.GetEventId()] = e.GetTaskScheduled().GetTaskExecutionId()
		}
		require.Len(t, ids, 2)
		return ids
	}

	first := build(t, 2, history...)
	second := build(t, 2, history...)
	firstIDs, secondIDs := inboxIDs(first), inboxIDs(second)

	for _, id := range []int32{1, 2} {
		assert.NotEmpty(t, firstIDs[id])
		assert.NotEqual(t, fmt.Sprintf("source-%d", id), firstIDs[id], "a rerun dispatches task %d under its source's TaskExecutionId", id)
		assert.NotEqual(t, firstIDs[id], secondIDs[id], "two reruns dispatch task %d under the same TaskExecutionId", id)
	}
	assert.Equal(t, "abc", first.Inbox[len(first.Inbox)-1].GetTaskScheduled().GetRerunParentInstanceInfo().GetInstanceID())

	// A completed activity is not dispatched again, so it keeps its ID and
	// still matches its completion.
	assert.Equal(t, []*backend.HistoryEvent{done, completed}, first.History[1:])

	for id, e := range map[int32]*backend.HistoryEvent{1: unfinished, 2: target} {
		assert.Equal(t, fmt.Sprintf("source-%d", id), e.GetTaskScheduled().GetTaskExecutionId(), "the fork changed its source's history")
	}
	assert.Nil(t, target.GetTaskScheduled().GetRerunParentInstanceInfo(), "the fork changed its source's history")
}

func startedEvent() *backend.HistoryEvent {
	return &protos.HistoryEvent{EventId: -1, EventType: &protos.HistoryEvent_ExecutionStarted{
		ExecutionStarted: &protos.ExecutionStartedEvent{Name: "wf"},
	}}
}

func raisedEvent() *backend.HistoryEvent {
	return &protos.HistoryEvent{EventId: -1, EventType: &protos.HistoryEvent_EventRaised{
		EventRaised: &protos.EventRaisedEvent{Name: "go"},
	}}
}

func timerCreatedEvent(id int32) *backend.HistoryEvent {
	return &protos.HistoryEvent{EventId: id, EventType: &protos.HistoryEvent_TimerCreated{
		TimerCreated: &protos.TimerCreatedEvent{},
	}}
}

func timerFiredEvent(id int32) *backend.HistoryEvent {
	return &protos.HistoryEvent{EventId: -1, EventType: &protos.HistoryEvent_TimerFired{
		TimerFired: &protos.TimerFiredEvent{TimerId: id},
	}}
}

func taskScheduledEvent(id int32) *backend.HistoryEvent {
	return &protos.HistoryEvent{EventId: id, EventType: &protos.HistoryEvent_TaskScheduled{
		TaskScheduled: &protos.TaskScheduledEvent{Name: "act"},
	}}
}

func eventIDs(events []*backend.HistoryEvent) []int32 {
	ids := make([]int32, 0, len(events))
	for _, e := range events {
		ids = append(ids, e.GetEventId())
	}
	return ids
}

// build forks history at the target event.
func build(t *testing.T, target int32, history ...*backend.HistoryEvent) *state.State {
	t.Helper()

	old := state.NewState(state.Options{})
	for _, e := range history {
		old.AddToHistory(e)
	}

	forked, err := New(Options{
		InstanceID:    "abc",
		NewInstanceID: "xyz",
		TargetEventID: target,
		OldState:      old,
	}).Build()
	require.NoError(t, err)

	return forked
}
