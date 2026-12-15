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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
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
			started, created, raised, fired, target := startedEvent(), timerCreatedEvent(0), raisedEvent(), timerFiredEvent(0), taskScheduledEvent(1)

			forked := build(t, 1, started, created, raised, fired, target)

			// Its creation moves to just before the firing, as an activity's
			// scheduling moves to its result.
			assert.Equal(t, []*backend.HistoryEvent{started, raised, created, fired}, forked.History)
			require.Len(t, forked.Inbox, 1)
			assertTaskRerun(t, target, forked.Inbox[0])
		})

	t.Run("a timer still running at the target is rerun",
		func(t *testing.T) {
			t.Parallel()
			started, created, target := startedEvent(), timerCreatedEvent(0), taskScheduledEvent(1)

			forked := build(t, 1, started, created, target)

			assert.Equal(t, []*backend.HistoryEvent{started}, forked.History)
			require.Len(t, forked.Inbox, 2)
			assert.True(t, proto.Equal(created, forked.Inbox[0]), "pending timer changed in rerun")
			assertTaskRerun(t, target, forked.Inbox[1])
		})

	t.Run("a firing with no timer before it stays where it is",
		func(t *testing.T) {
			t.Parallel()
			started, fired, created, target := startedEvent(), timerFiredEvent(0), timerCreatedEvent(0), taskScheduledEvent(1)

			forked := build(t, 1, started, fired, created, target)

			assert.Equal(t, []*backend.HistoryEvent{started, fired}, forked.History)
			require.Len(t, forked.Inbox, 2)
			assert.True(t, proto.Equal(created, forked.Inbox[0]), "pending timer changed in rerun")
			assertTaskRerun(t, target, forked.Inbox[1])
		})
}

func assertTaskRerun(t *testing.T, source, got *backend.HistoryEvent) {
	t.Helper()
	require.Nil(t, source.GetTaskScheduled().GetRerunParentInstanceInfo(), "fork modified the source task")
	want := proto.CloneOf(source)
	want.GetTaskScheduled().RerunParentInstanceInfo = &protos.RerunParentInstanceInfo{InstanceID: "abc"}
	assert.True(t, proto.Equal(got, want), "rerun task = %v, want %v", got, want)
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

func TestBuildChildAsIndependentWorkflow(t *testing.T) {
	old := state.NewState(state.Options{})
	started := startedEvent()
	started.GetExecutionStarted().ParentInstance = &protos.ParentInstanceInfo{
		TaskScheduledId:  4,
		WorkflowInstance: &protos.WorkflowInstance{InstanceId: "parent"},
	}
	old.AddToHistory(started)
	nested := &protos.HistoryEvent{
		EventId: 1,
		EventType: &protos.HistoryEvent_ChildWorkflowInstanceCreated{
			ChildWorkflowInstanceCreated: &protos.ChildWorkflowInstanceCreatedEvent{InstanceId: "original-nested"},
		},
	}
	target := taskScheduledEvent(2)
	target.GetTaskScheduled().Input = wrapperspb.String("original-input")
	old.AddToHistory(nested)
	old.AddToHistory(target)
	originalStart, originalNested, originalTarget := proto.CloneOf(started), proto.CloneOf(nested), proto.CloneOf(target)

	// Repeated forks detach the new start and rewrite replay events without
	// changing the source history on this host.
	for _, id := range []string{"first", "second"} {
		forked, err := New(Options{
			InstanceID: "parent:0004", NewInstanceID: id, OldState: old,
			TargetEventID: 2, OverwriteInput: true, Input: wrapperspb.String(id),
		}).Build()
		require.NoError(t, err)
		require.Len(t, forked.History, 1)
		assert.Nil(t, forked.History[0].GetExecutionStarted().GetParentInstance())
		require.Len(t, forked.Inbox, 2)
		assert.Equal(t, id+":0001", forked.Inbox[0].GetChildWorkflowInstanceCreated().GetInstanceId())
		assert.Equal(t, id, forked.Inbox[1].GetTaskScheduled().GetInput().GetValue())
		assert.True(t, proto.Equal(originalStart, old.History[0]), "fork changed the source parent relationship")
		assert.True(t, proto.Equal(originalNested, old.History[1]), "fork changed the source nested workflow ID")
		assert.True(t, proto.Equal(originalTarget, old.History[2]), "fork changed the source task or its metadata")
	}
}
