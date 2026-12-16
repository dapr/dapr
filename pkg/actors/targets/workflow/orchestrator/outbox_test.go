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

package orchestrator

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/fake"
	actorreminders "github.com/dapr/dapr/pkg/actors/reminders"
	remindersfake "github.com/dapr/dapr/pkg/actors/reminders/fake"
	actorstate "github.com/dapr/dapr/pkg/actors/state"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/messages"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

// Test_savePartialDispatch_withholdsSentEvents pins that a turn saved after a
// failed dispatch records neither the EventSent in history nor the event in
// the outbox: the retried turn sends it again, so delivering it now would
// deliver it twice under two timestamps.
func Test_savePartialDispatch_withholdsSentEvents(t *testing.T) {
	t.Parallel()

	var saved []string
	fakeState := statefake.New().
		WithTransactionalStateOperationFn(func(_ context.Context, _ bool, req *actorapi.TransactionalRequest, _ bool) error {
			for _, op := range req.Operations {
				if u, ok := op.Request.(actorapi.TransactionalUpsert); ok {
					saved = append(saved, u.Key)
				}
			}
			return nil
		})
	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors: fake.New().
			WithReminders(func(context.Context) (actorreminders.Interface, error) { return remindersfake.New(), nil }).
			WithState(func(context.Context) (actorstate.Interface, error) { return fakeState, nil }),
	})
	require.NoError(t, err)
	o := fact.GetOrCreate("wf-1").(*orchestrator)

	st := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"})
	rs := &backend.WorkflowRuntimeState{NewEvents: []*backend.HistoryEvent{
		{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}},
		{EventId: 0, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_EventSent{EventSent: &protos.EventSentEvent{InstanceId: "b", Name: "ping"}}},
	}}

	err = o.savePartialDispatch(t.Context(), st, rs, nil, messages.DispatchResult{}, messages.DispatchResult{}, errors.New("dispatch failed"))
	require.Error(t, err)

	assert.False(t, st.HasOutbox())
	require.Len(t, st.History, 1)
	assert.Nil(t, st.History[0].GetEventSent())
	assert.NotContains(t, saved, "send-event-outbox")
	assert.Len(t, rs.GetNewEvents(), 2, "the runtime state keeps its events for the retry")
}

// Test_eventNotifyReminder_oneDeliveryAtATime pins that the event-notify
// reminder does not deliver while a background delivery runs: it fails so
// the scheduler fires it again, and leaves the guard to the running one.
func Test_eventNotifyReminder_oneDeliveryAtATime(t *testing.T) {
	t.Parallel()

	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors: fake.New().
			WithReminders(func(context.Context) (actorreminders.Interface, error) { return remindersfake.New(), nil }).
			WithState(func(context.Context) (actorstate.Interface, error) { return statefake.New(), nil }),
	})
	require.NoError(t, err)
	o := fact.GetOrCreate("wf-1").(*orchestrator)

	o.outboxBusy.Store(true)
	require.ErrorContains(t, o.InvokeReminder(t.Context(), &actorapi.Reminder{Name: reminderNameEventNotify}), "outbox delivery already running")
	assert.True(t, o.outboxBusy.Load(), "the running delivery keeps the guard")
}
