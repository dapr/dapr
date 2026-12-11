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

package activity

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

// Test_ReminderPayload_PreservesPropagation verifies that the reminder data
// round-trip preserves the full ActivityInvocation, including the propagated
// history
func Test_ReminderPayload_PreservesPropagation(t *testing.T) {
	original := &protos.ActivityInvocation{
		HistoryEvent: &protos.HistoryEvent{
			EventId: 7,
			EventType: &protos.HistoryEvent_TaskScheduled{
				TaskScheduled: &protos.TaskScheduledEvent{
					Name:  "CallLLM",
					Input: wrapperspb.String(`{"prompt":"hi"}`),
				},
			},
		},
		PropagatedHistory: &protos.PropagatedHistory{
			Scope: protos.HistoryPropagationScope_HISTORY_PROPAGATION_SCOPE_LINEAGE,
			Chunks: []*protos.PropagatedHistoryChunk{
				{
					AppId:        "app0",
					InstanceId:   "wf-1",
					WorkflowName: "parentWf",
					RawEvents: [][]byte{
						mustMarshalHistoryEvent(t, &protos.HistoryEvent{
							EventId: 1,
							EventType: &protos.HistoryEvent_ExecutionStarted{
								ExecutionStarted: &protos.ExecutionStartedEvent{Name: "parentWf"},
							},
						}),
						mustMarshalHistoryEvent(t, &protos.HistoryEvent{
							EventId: 2,
							EventType: &protos.HistoryEvent_TaskScheduled{
								TaskScheduled: &protos.TaskScheduledEvent{Name: "someEarlierActivity"},
							},
						}),
					},
				},
			},
		},
	}

	// Simulate createActivityReminder: marshal the ActivityInvocation
	data, err := anypb.New(original)
	require.NoError(t, err, "marshal to anypb.Any should succeed")

	// Simulate handleReminder: unmarshal from reminder.Data back into a
	// fresh ActivityInvocation and verify all propagation fields
	var decoded protos.ActivityInvocation
	require.NoError(t, data.UnmarshalTo(&decoded), "unmarshal from anypb.Any should succeed")

	require.NotNil(t, decoded.GetHistoryEvent(), "HistoryEvent should survive reminder round-trip")
	assert.Equal(t, int32(7), decoded.GetHistoryEvent().GetEventId())
	assert.Equal(t, "CallLLM", decoded.GetHistoryEvent().GetTaskScheduled().GetName())
	ph := decoded.GetPropagatedHistory()
	require.NotNil(t, ph, "PropagatedHistory should survive reminder round-trip (durability guarantee)")
	assert.Equal(t, protos.HistoryPropagationScope_HISTORY_PROPAGATION_SCOPE_LINEAGE, ph.GetScope())
	require.Len(t, ph.GetChunks(), 1, "propagated chunks should be preserved")
	assert.Equal(t, "app0", ph.GetChunks()[0].GetAppId())
	assert.Equal(t, "parentWf", ph.GetChunks()[0].GetWorkflowName())
	assert.Len(t, ph.GetChunks()[0].GetRawEvents(), 2, "chunk's rawEvents should be preserved")
}

func mustMarshalHistoryEvent(t *testing.T, e *protos.HistoryEvent) []byte {
	t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(e)
	require.NoError(t, err)
	return b
}

// Test_DecodeActivityInvocation_LegacyHistoryEventPayload verifies backward
// compatibility: activity payloads marshaled by pre-propagation orchestrators
// contain a raw HistoryEvent (no envelope, no PropagatedHistory). The new
// receiver code must still decode these without error after a rolling
// upgrade. Output: an ActivityInvocation with the HistoryEvent filled in and
// nil PropagatedHistory.
func Test_DecodeActivityInvocation_LegacyHistoryEventPayload(t *testing.T) {
	// Simulate what an OLD orchestrator would have sent: just a raw
	// HistoryEvent proto, no ActivityInvocation envelope.
	legacyEvent := &backend.HistoryEvent{
		EventId: 5,
		EventType: &protos.HistoryEvent_TaskScheduled{
			TaskScheduled: &protos.TaskScheduledEvent{
				Name:  "legacyActivity",
				Input: wrapperspb.String(`{"hello":"world"}`),
			},
		},
	}
	data, err := proto.Marshal(legacyEvent)
	require.NoError(t, err)

	// Try the new ActivityInvocation envelope format first. Fall back to
	// the legacy raw HistoryEvent payload for reminders created by
	// pre-propagation code
	invocation, _, err := decodeActivityInvocation(data)
	require.NoError(t, err, "should decode legacy HistoryEvent payload without error")
	require.NotNil(t, invocation)
	require.NotNil(t, invocation.GetHistoryEvent())
	assert.Equal(t, int32(5), invocation.GetHistoryEvent().GetEventId())
	assert.Equal(t, "legacyActivity", invocation.GetHistoryEvent().GetTaskScheduled().GetName())
	assert.Nil(t, invocation.GetPropagatedHistory(), "legacy payloads have no propagation")
}

// Test_DecodeActivityInvocation_NewEnvelopePayload verifies the happy path —
// a new ActivityInvocation envelope round-trips correctly and preserves
// both HistoryEvent & PropagatedHistory.
func Test_DecodeActivityInvocation_NewEnvelopePayload(t *testing.T) {
	original := &protos.ActivityInvocation{
		HistoryEvent: &protos.HistoryEvent{
			EventId: 9,
			EventType: &protos.HistoryEvent_TaskScheduled{
				TaskScheduled: &protos.TaskScheduledEvent{Name: "newActivity"},
			},
		},
		PropagatedHistory: &protos.PropagatedHistory{
			Scope: protos.HistoryPropagationScope_HISTORY_PROPAGATION_SCOPE_LINEAGE,
		},
	}
	data, err := proto.Marshal(original)
	require.NoError(t, err)

	// Try the new ActivityInvocation envelope format first. Fall back to
	// the legacy raw HistoryEvent payload for reminders created by
	// pre-propagation code
	invocation, _, err := decodeActivityInvocation(data)
	require.NoError(t, err)
	require.NotNil(t, invocation.GetHistoryEvent())
	assert.Equal(t, "newActivity", invocation.GetHistoryEvent().GetTaskScheduled().GetName())
	require.NotNil(t, invocation.GetPropagatedHistory())
	assert.Equal(t, protos.HistoryPropagationScope_HISTORY_PROPAGATION_SCOPE_LINEAGE, invocation.GetPropagatedHistory().GetScope())
}

// Test_ReminderData_LegacyHistoryEventPayload verifies the reminder
// round-trip fallback
func Test_ReminderData_LegacyHistoryEventPayload(t *testing.T) {
	legacyEvent := &backend.HistoryEvent{
		EventId: 11,
		EventType: &protos.HistoryEvent_TaskScheduled{
			TaskScheduled: &protos.TaskScheduledEvent{Name: "staleActivity"},
		},
	}
	// Simulate what pre-propagation createActivityReminder would have written to
	// reminder.Data: anypb.Any wrapping a HistoryEvent (not ActivityInvocation).
	legacyData, err := anypb.New(legacyEvent)
	require.NoError(t, err)
	var invocation protos.ActivityInvocation
	primaryErr := legacyData.UnmarshalTo(&invocation)
	require.Error(t, primaryErr, "decoding legacy payload as ActivityInvocation must fail so the fallback triggers")

	// Fallback path: unmarshal as HistoryEvent.
	var event backend.HistoryEvent
	require.NoError(t, legacyData.UnmarshalTo(&event), "fallback to HistoryEvent must succeed")
	assert.Equal(t, int32(11), event.GetEventId())
	assert.Equal(t, "staleActivity", event.GetTaskScheduled().GetName())
}

// Test_ReminderPayload_NilPropagation verifies that an ActivityInvocation
// with no propagation still round-trips correctly — must not
// panic/corrupt the HistoryEvent.
func Test_ReminderPayload_NilPropagation(t *testing.T) {
	// PropagatedHistory is nil — activity was called without propagation.
	original := &protos.ActivityInvocation{
		HistoryEvent: &protos.HistoryEvent{
			EventId: 3,
			EventType: &protos.HistoryEvent_TaskScheduled{
				TaskScheduled: &protos.TaskScheduledEvent{Name: "plainActivity"},
			},
		},
	}

	data, err := anypb.New(original)
	require.NoError(t, err)

	var decoded protos.ActivityInvocation
	require.NoError(t, data.UnmarshalTo(&decoded))

	require.NotNil(t, decoded.GetHistoryEvent())
	assert.Equal(t, "plainActivity", decoded.GetHistoryEvent().GetTaskScheduled().GetName())
	assert.Nil(t, decoded.GetPropagatedHistory(), "nil propagation should remain nil after round-trip")
}

// captureScheduler is a scheduler.Interface stub that records every
// CreateReminderRequest so tests can assert on the failure policy.
type captureScheduler struct {
	mu      sync.Mutex
	creates []*actorapi.CreateReminderRequest
}

func (c *captureScheduler) Close() error { return nil }

func (c *captureScheduler) Get(context.Context, *actorapi.GetReminderRequest) (*actorapi.Reminder, error) {
	return nil, nil
}

func (c *captureScheduler) Create(_ context.Context, req *actorapi.CreateReminderRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.creates = append(c.creates, req)
	return nil
}

func (c *captureScheduler) Delete(context.Context, *actorapi.DeleteReminderRequest) error {
	return nil
}

func (c *captureScheduler) DeleteByActorID(context.Context, *actorapi.DeleteRemindersByActorIDRequest) error {
	return nil
}

func (c *captureScheduler) List(context.Context, *actorapi.ListRemindersRequest) ([]*actorapi.Reminder, error) {
	return nil, nil
}

const testActivityActorType = "dapr.internal.default.testapp.activity"

// Test_createActivityReminder_pullFlag pins that the run-activity reminder
// carries the pull flag exactly when the configured dispatch mode resolves to
// pull for the activity name, and never without a resolver or a name.
func Test_createActivityReminder_pullFlag(t *testing.T) {
	t.Parallel()

	invocation := &protos.ActivityInvocation{
		HistoryEvent: &protos.HistoryEvent{
			EventId: 1,
			EventType: &protos.HistoryEvent_TaskScheduled{
				TaskScheduled: &protos.TaskScheduledEvent{Name: "Transcode"},
			},
		},
	}
	name := "Transcode"
	other := "SendEmail"

	create := func(t *testing.T, resolver func(string) bool, activityName *string) *actorapi.CreateReminderRequest {
		t.Helper()
		sched := &captureScheduler{}
		f := &factory{
			actorType:    testActivityActorType,
			reminders:    sched,
			dispatchPull: resolver,
		}
		require.NoError(t, f.createActivityReminder(t.Context(), "wf::1::0", invocation, time.Now(), activityName, priority{}))
		sched.mu.Lock()
		defer sched.mu.Unlock()
		require.Len(t, sched.creates, 1)
		return sched.creates[0]
	}

	assert.False(t, create(t, nil, &name).Pull, "no resolver means hashed dispatch")
	assert.False(t, create(t, func(string) bool { return true }, nil).Pull, "no activity name cannot resolve a mode")
	assert.True(t, create(t, func(n string) bool { return n == name }, &name).Pull)
	assert.False(t, create(t, func(n string) bool { return n == name }, &other).Pull)

	pulled := create(t, func(string) bool { return true }, &name)
	require.NotNil(t, pulled.GroupKey)
	assert.Equal(t, "wf", *pulled.GroupKey, "a pull reminder groups by its workflow instance")
	assert.Nil(t, create(t, nil, &name).GroupKey, "a hashed reminder has no group")
}

// Test_reminderRetryPoliciesAreJittered pins the retry failure policy on the
// activity and activity-result reminder create paths: retry forever with a
// jittered interval drawn from [RetryBackoffBase, RetryBackoffCap), not a
// constant 1s that retries every failed reminder in the fleet in lockstep.
func Test_reminderRetryPoliciesAreJittered(t *testing.T) {
	t.Parallel()

	sched := &captureScheduler{}
	f := &factory{
		actorType:         "dapr.internal.default.testapp.activity",
		workflowActorType: "dapr.internal.default.testapp.workflow",
		reminders:         sched,
	}

	const actorID = "activity-1"

	invocation := &protos.ActivityInvocation{
		HistoryEvent: &protos.HistoryEvent{
			EventId: 1,
			EventType: &protos.HistoryEvent_TaskScheduled{
				TaskScheduled: &protos.TaskScheduledEvent{Name: "act"},
			},
		},
	}
	require.NoError(t, f.createActivityReminder(t.Context(), actorID, invocation, time.Now(), nil, priority{}))

	result := &backend.HistoryEvent{
		EventId: -1,
		EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 1},
		},
	}
	require.NoError(t, f.createWorkflowResultReminder(t.Context(), f.workflowActorType, "wf-1", "exec-1", result))

	// Repeated creates so the decorrelation assertion below has enough draws.
	for range 50 {
		require.NoError(t, f.createActivityReminder(t.Context(), actorID, invocation, time.Now(), nil, priority{}))
	}

	sched.mu.Lock()
	defer sched.mu.Unlock()
	require.Len(t, sched.creates, 52)
	assert.Equal(t, "exec-1", common.ActivityResultParentExecutionID(sched.creates[1].Name),
		"the result reminder carries the dispatching execution ID")

	seen := make(map[time.Duration]struct{})
	for _, req := range sched.creates {
		constant := req.FailurePolicy.GetConstant()
		require.NotNil(t, constant)
		assert.Nil(t, constant.MaxRetries)

		interval := constant.GetInterval().AsDuration()
		assert.GreaterOrEqual(t, interval, common.RetryBackoffBase)
		assert.Less(t, interval, common.RetryBackoffCap)
		seen[interval] = struct{}{}
	}

	// Draws must actually decorrelate across creates.
	assert.Greater(t, len(seen), 1)
}

// Test_createReminderClampsPastDueTime: a past dueTime would replay the
// elapsed backlog as a retry burst on every failed trigger.
func Test_createReminderClampsPastDueTime(t *testing.T) {
	t.Parallel()

	sched := &captureScheduler{}
	f := &factory{
		actorType: "dapr.internal.default.testapp.activity",
		reminders: sched,
	}

	invocation := &protos.ActivityInvocation{
		HistoryEvent: &protos.HistoryEvent{
			EventId: 1,
			EventType: &protos.HistoryEvent_TaskScheduled{
				TaskScheduled: &protos.TaskScheduledEvent{Name: "act"},
			},
		},
	}

	start := time.Now()
	require.NoError(t, f.createActivityReminder(t.Context(), "activity-1", invocation, start.Add(-time.Hour), nil, priority{}))

	future := start.Add(time.Hour)
	require.NoError(t, f.createActivityReminder(t.Context(), "activity-1", invocation, future, nil, priority{}))

	sched.mu.Lock()
	defer sched.mu.Unlock()
	require.Len(t, sched.creates, 2)

	clamped, err := time.Parse(time.RFC3339Nano, sched.creates[0].DueTime)
	require.NoError(t, err)
	assert.False(t, clamped.Before(start), "a past dueTime must be clamped to the create time")
	assert.False(t, clamped.After(time.Now()))

	kept, err := time.Parse(time.RFC3339Nano, sched.creates[1].DueTime)
	require.NoError(t, err)
	assert.True(t, kept.Equal(future), "a future dueTime must be preserved so delays are honoured")
}
