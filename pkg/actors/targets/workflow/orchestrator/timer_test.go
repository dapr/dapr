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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/fake"
	remindersfake "github.com/dapr/dapr/pkg/actors/reminders/fake"
	actorstate "github.com/dapr/dapr/pkg/actors/state"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

func Test_timerReminderName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		timerID int32
		want    string
	}{
		{0, "timer-0"},
		{1, "timer-1"},
		{42, "timer-42"},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, timerReminderName(tt.timerID))
	}
}

func Test_hasUnfiredTimers(t *testing.T) {
	t.Parallel()

	timerCreated := func(eventID int32) *protos.HistoryEvent {
		return &protos.HistoryEvent{
			EventId: eventID,
			EventType: &protos.HistoryEvent_TimerCreated{
				TimerCreated: &protos.TimerCreatedEvent{},
			},
		}
	}

	timerFired := func(timerID int32) *protos.HistoryEvent {
		return &protos.HistoryEvent{
			EventId: -1,
			EventType: &protos.HistoryEvent_TimerFired{
				TimerFired: &protos.TimerFiredEvent{
					TimerId: timerID,
				},
			},
		}
	}

	t.Run("empty state returns false", func(t *testing.T) {
		t.Parallel()
		assert.False(t, hasUnfiredTimers(&protos.WorkflowRuntimeState{}))
	})

	t.Run("no timers returns false", func(t *testing.T) {
		t.Parallel()
		rs := &protos.WorkflowRuntimeState{
			NewEvents: []*protos.HistoryEvent{
				{EventType: &protos.HistoryEvent_EventRaised{
					EventRaised: &protos.EventRaisedEvent{Name: "foo"},
				}},
			},
		}
		assert.False(t, hasUnfiredTimers(rs))
	})

	t.Run("created without fired returns true", func(t *testing.T) {
		t.Parallel()
		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{timerCreated(0)},
		}
		assert.True(t, hasUnfiredTimers(rs))
	})

	t.Run("created and fired returns false", func(t *testing.T) {
		t.Parallel()
		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{timerCreated(0), timerFired(0)},
		}
		assert.False(t, hasUnfiredTimers(rs))
	})

	t.Run("two created one fired returns true", func(t *testing.T) {
		t.Parallel()
		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{timerCreated(0), timerCreated(1)},
			NewEvents: []*protos.HistoryEvent{timerFired(0)},
		}
		assert.True(t, hasUnfiredTimers(rs))
	})

	t.Run("all fired returns false", func(t *testing.T) {
		t.Parallel()
		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{timerCreated(0), timerCreated(1), timerFired(0)},
			NewEvents: []*protos.HistoryEvent{timerFired(1)},
		}
		assert.False(t, hasUnfiredTimers(rs))
	})

	t.Run("timer in NewEvents only returns true", func(t *testing.T) {
		t.Parallel()
		rs := &protos.WorkflowRuntimeState{
			NewEvents: []*protos.HistoryEvent{timerCreated(0)},
		}
		assert.True(t, hasUnfiredTimers(rs))
	})
}

func Test_deleteAllReminders(t *testing.T) {
	t.Parallel()

	newOrchestrator := func(reminders *remindersfake.Fake) *orchestrator {
		return &orchestrator{
			factory: &factory{
				appID:             "testapp",
				activityActorType: "dapr.internal.default.testapp.activity",
				reminders:         reminders,
				actorTypeBuilder:  common.NewActorTypeBuilder("default"),
			},
			actorID: "wf-123",
		}
	}

	t.Run("deletes workflow and activity reminders", func(t *testing.T) {
		t.Parallel()
		var gotReqs []*actorapi.DeleteRemindersByActorIDRequest
		reminders := remindersfake.New().WithDeleteByActorID(func(_ context.Context, req *actorapi.DeleteRemindersByActorIDRequest) error {
			gotReqs = append(gotReqs, req)
			return nil
		})
		o := newOrchestrator(reminders)

		err := o.deleteAllReminders(t.Context())
		require.NoError(t, err)
		require.Len(t, gotReqs, 2)

		assert.Equal(t, "dapr.internal.default.testapp.workflow", gotReqs[0].ActorType)
		assert.Equal(t, "wf-123", gotReqs[0].ActorID)
		assert.False(t, gotReqs[0].MatchIDAsPrefix)

		assert.Equal(t, "dapr.internal.default.testapp.activity", gotReqs[1].ActorType)
		assert.Equal(t, "wf-123::", gotReqs[1].ActorID)
		assert.True(t, gotReqs[1].MatchIDAsPrefix)
	})

	t.Run("workflow reminder delete error stops and returns", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		reminders := remindersfake.New().WithDeleteByActorID(func(_ context.Context, _ *actorapi.DeleteRemindersByActorIDRequest) error {
			callCount++
			return errors.New("scheduler unavailable")
		})
		o := newOrchestrator(reminders)

		err := o.deleteAllReminders(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "scheduler unavailable")
		assert.Equal(t, 1, callCount)
	})

	t.Run("activity reminder delete error is returned", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		reminders := remindersfake.New().WithDeleteByActorID(func(_ context.Context, _ *actorapi.DeleteRemindersByActorIDRequest) error {
			callCount++
			if callCount == 1 {
				return nil
			}
			return errors.New("activity delete failed")
		})
		o := newOrchestrator(reminders)

		err := o.deleteAllReminders(t.Context())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "activity delete failed")
		assert.Equal(t, 2, callCount)
	})
}

func Test_deleteCancelledEventTimers(t *testing.T) {
	t.Parallel()

	eventName := func(name string) *string { return &name }

	timerCreated := func(eventID int32, name *string) *protos.HistoryEvent {
		return &protos.HistoryEvent{
			EventId: eventID,
			EventType: &protos.HistoryEvent_TimerCreated{
				TimerCreated: &protos.TimerCreatedEvent{
					Name: name,
				},
			},
		}
	}

	timerCreatedWithOrigin := func(eventID int32, eventName string) *protos.HistoryEvent {
		return &protos.HistoryEvent{
			EventId: eventID,
			EventType: &protos.HistoryEvent_TimerCreated{
				TimerCreated: &protos.TimerCreatedEvent{
					Name: &eventName,
					Origin: &protos.TimerCreatedEvent_ExternalEvent{
						ExternalEvent: &protos.TimerOriginExternalEvent{
							Name: eventName,
						},
					},
				},
			},
		}
	}

	timerFired := func(timerID int32) *protos.HistoryEvent {
		return &protos.HistoryEvent{
			EventId: -1,
			EventType: &protos.HistoryEvent_TimerFired{
				TimerFired: &protos.TimerFiredEvent{
					TimerId: timerID,
				},
			},
		}
	}

	eventRaised := func(name string) *protos.HistoryEvent {
		return &protos.HistoryEvent{
			EventId: -1,
			EventType: &protos.HistoryEvent_EventRaised{
				EventRaised: &protos.EventRaisedEvent{
					Name: name,
				},
			},
		}
	}

	newOrchestrator := func(reminders *remindersfake.Fake) *orchestrator {
		return &orchestrator{
			factory: &factory{
				appID:            "testapp",
				reminders:        reminders,
				actorTypeBuilder: common.NewActorTypeBuilder("default"),
			},
			actorID: "wf-123",
		}
	}

	t.Run("no new events returns nil", func(t *testing.T) {
		t.Parallel()
		o := newOrchestrator(remindersfake.New())

		err := o.deleteCancelledEventTimers(t.Context(), &protos.WorkflowRuntimeState{})
		require.NoError(t, err)
	})

	t.Run("no EventRaised in new events returns nil", func(t *testing.T) {
		t.Parallel()
		o := newOrchestrator(remindersfake.New())

		rs := &protos.WorkflowRuntimeState{
			NewEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
	})

	t.Run("EventRaised with no matching timer does not delete", func(t *testing.T) {
		t.Parallel()
		deleteCalled := false
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			deleteCalled = true
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.False(t, deleteCalled)
	})

	t.Run("EventRaised matches timer in OldEvents and deletes it", func(t *testing.T) {
		t.Parallel()
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Equal(t, []string{"timer-0"}, deletedNames)
	})

	t.Run("EventRaised matches timer in NewEvents and deletes it", func(t *testing.T) {
		t.Parallel()
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			NewEvents: []*protos.HistoryEvent{
				timerCreated(5, eventName("bar")),
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Equal(t, []string{"timer-5"}, deletedNames)
	})

	t.Run("event name matching is case insensitive", func(t *testing.T) {
		t.Parallel()
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("MyEvent")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("MYEVENT"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Equal(t, []string{"timer-0"}, deletedNames)
	})

	t.Run("already fired timer is not cancelled", func(t *testing.T) {
		t.Parallel()
		deleteCalled := false
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			deleteCalled = true
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
				timerFired(0),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.False(t, deleteCalled)
	})

	t.Run("origin.external_event with Name matches and deletes timer", func(t *testing.T) {
		t.Parallel()
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreatedWithOrigin(3, "myevent"),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("myevent"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Equal(t, []string{"timer-3"}, deletedNames)
	})

	t.Run("timer with ActivityRetry origin is not cancelled by EventRaised", func(t *testing.T) {
		t.Parallel()
		deleteCalled := false
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			deleteCalled = true
			return nil
		})
		o := newOrchestrator(reminders)

		// Name is set and matches the EventRaised name. Without the
		// origin-based exclusion this timer would be incorrectly deleted.
		matchingName := "bar"
		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				{
					EventId: 0,
					EventType: &protos.HistoryEvent_TimerCreated{
						TimerCreated: &protos.TimerCreatedEvent{
							Name: &matchingName,
							Origin: &protos.TimerCreatedEvent_ActivityRetry{
								ActivityRetry: &protos.TimerOriginActivityRetry{
									TaskExecutionId: "exec-123",
								},
							},
						},
					},
				},
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.False(t, deleteCalled)
	})

	t.Run("user timer with CreateTimer origin is not cancelled by EventRaised", func(t *testing.T) {
		t.Parallel()
		deleteCalled := false
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			deleteCalled = true
			return nil
		})
		o := newOrchestrator(reminders)

		// A user durable timer named identically to the event. Pairing is
		// keyed on origin.external_event, not Name, so it must not be consumed.
		matchingName := "bar"
		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				{
					EventId: 0,
					EventType: &protos.HistoryEvent_TimerCreated{
						TimerCreated: &protos.TimerCreatedEvent{
							Name: &matchingName,
							Origin: &protos.TimerCreatedEvent_CreateTimer{
								CreateTimer: &protos.TimerOriginCreateTimer{},
							},
						},
					},
				},
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.False(t, deleteCalled)
	})

	t.Run("timer with ChildWorkflowRetry origin is not cancelled by EventRaised", func(t *testing.T) {
		t.Parallel()
		deleteCalled := false
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			deleteCalled = true
			return nil
		})
		o := newOrchestrator(reminders)

		// Name is set and matches the EventRaised name. Without the
		// origin-based exclusion this timer would be incorrectly deleted.
		matchingName := "bar"
		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				{
					EventId: 0,
					EventType: &protos.HistoryEvent_TimerCreated{
						TimerCreated: &protos.TimerCreatedEvent{
							Name: &matchingName,
							Origin: &protos.TimerCreatedEvent_ChildWorkflowRetry{
								ChildWorkflowRetry: &protos.TimerOriginChildWorkflowRetry{
									InstanceId: "child-123",
								},
							},
						},
					},
				},
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.False(t, deleteCalled)
	})

	t.Run("timer without Name field is ignored", func(t *testing.T) {
		t.Parallel()
		deleteCalled := false
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			deleteCalled = true
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, nil), // plain timer, not from WaitForSingleEvent
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.False(t, deleteCalled)
	})

	t.Run("FIFO: one EventRaised consumes only the first matching timer", func(t *testing.T) {
		t.Parallel()
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
				timerCreated(1, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Equal(t, []string{"timer-0"}, deletedNames)
	})

	t.Run("multiple EventRaised consume multiple timers FIFO", func(t *testing.T) {
		t.Parallel()
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
				timerCreated(1, eventName("bar")),
				timerCreated(2, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Equal(t, []string{"timer-0", "timer-1"}, deletedNames)
	})

	t.Run("multiple event names handled independently", func(t *testing.T) {
		t.Parallel()
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("foo")),
				timerCreated(1, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("foo"),
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Len(t, deletedNames, 2)
		assert.Contains(t, deletedNames, "timer-0")
		assert.Contains(t, deletedNames, "timer-1")
	})

	t.Run("delete request uses correct actor type and ID", func(t *testing.T) {
		t.Parallel()
		var gotReq *actorapi.DeleteReminderRequest
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			gotReq = req
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		require.NotNil(t, gotReq)
		assert.Equal(t, "timer-0", gotReq.Name)
		assert.Equal(t, "dapr.internal.default.testapp.workflow", gotReq.ActorType)
		assert.Equal(t, "wf-123", gotReq.ActorID)
	})

	t.Run("NotFound error from delete is ignored", func(t *testing.T) {
		t.Parallel()
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			return status.Error(codes.NotFound, "job not found")
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
	})

	t.Run("non-NotFound error from delete is returned", func(t *testing.T) {
		t.Parallel()
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			return errors.New("connection refused")
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "connection refused")
	})

	t.Run("gRPC error other than NotFound is returned", func(t *testing.T) {
		t.Parallel()
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			return status.Error(codes.Internal, "internal error")
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "internal error")
	})

	t.Run("NotFound on first delete does not prevent second delete", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			callCount++
			if callCount == 1 {
				return status.Error(codes.NotFound, "job not found")
			}
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
				timerCreated(1, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Equal(t, 2, callCount)
		assert.Equal(t, []string{"timer-1"}, deletedNames)
	})

	t.Run("error on first delete stops processing", func(t *testing.T) {
		t.Parallel()
		callCount := 0
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			callCount++
			if callCount == 1 {
				return errors.New("connection refused")
			}
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("foo")),
				timerCreated(1, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("foo"),
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.Error(t, err)
		assert.Equal(t, 1, callCount)
	})

	t.Run("EventRaised in OldEvents does not trigger deletion", func(t *testing.T) {
		t.Parallel()
		deleteCalled := false
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			deleteCalled = true
			return nil
		})
		o := newOrchestrator(reminders)

		// Both the timer and event are in OldEvents (already processed).
		// No new EventRaised in NewEvents, so nothing should be deleted.
		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
				eventRaised("bar"),
			},
			NewEvents: []*protos.HistoryEvent{},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.False(t, deleteCalled)
	})

	t.Run("fired timer in NewEvents is excluded", func(t *testing.T) {
		t.Parallel()
		deleteCalled := false
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			deleteCalled = true
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			NewEvents: []*protos.HistoryEvent{
				timerCreated(0, eventName("bar")),
				timerFired(0),
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.False(t, deleteCalled)
	})

	t.Run("timer cancelled in a previous run does not absorb a new cancellation", func(t *testing.T) {
		t.Parallel()
		// Same-name waits across runs: timer-1 was already cancelled when the
		// old event was consumed. The new event must cancel timer-4, not
		// re-delete the long-dead timer-1.
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(1, eventName("bar")),
				eventRaised("bar"),
				timerCreated(4, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Equal(t, []string{"timer-4"}, deletedNames)
	})

	t.Run("old event preceding its wait's timer defers pairing to the next event", func(t *testing.T) {
		t.Parallel()
		// An event buffered before its wait was armed precedes the wait's
		// TimerCreated in history. It must not consume that later timer; the
		// next new event picks it up instead.
		var deletedNames []string
		reminders := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deletedNames = append(deletedNames, req.Name)
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			OldEvents: []*protos.HistoryEvent{
				timerCreated(1, eventName("bar")),
				eventRaised("bar"),
				eventRaised("bar"),
				timerCreated(4, eventName("bar")),
			},
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.Equal(t, []string{"timer-4"}, deletedNames)
	})

	t.Run("timer created after the new event in the same run is not deleted", func(t *testing.T) {
		t.Parallel()
		// A timer created after the event guards a still-armed wait, so its
		// reminder must survive.
		deleteCalled := false
		reminders := remindersfake.New().WithDelete(func(_ context.Context, _ *actorapi.DeleteReminderRequest) error {
			deleteCalled = true
			return nil
		})
		o := newOrchestrator(reminders)

		rs := &protos.WorkflowRuntimeState{
			NewEvents: []*protos.HistoryEvent{
				eventRaised("bar"),
				timerCreated(2, eventName("bar")),
			},
		}
		err := o.deleteCancelledEventTimers(t.Context(), rs)
		require.NoError(t, err)
		assert.False(t, deleteCalled)
	})
}

// Test_runWorkflow_staleTimerFiring verifies that a timer reminder's firing
// is fed to a turn only when it resolves a timer history is waiting on. A
// firing of a timer history has not created, or has created due at another
// time, is what a turn whose save failed leaves armed, and the turn that runs
// again would otherwise get its new timer completed early. Each drop is acked
// without running a turn, after the cache it was judged on is confirmed.
func Test_runWorkflow_staleTimerFiring(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-stale-timer-firing"
	const timerID int32 = 0
	fireAt := timestamppb.New(time.Now().Add(time.Hour))
	earlier := timestamppb.New(fireAt.AsTime().Add(-time.Second))

	base := terminalHistory(instanceID)[:2]
	with := func(events ...*backend.HistoryEvent) []*backend.HistoryEvent {
		return append(append([]*backend.HistoryEvent{}, base...), events...)
	}
	created := func(at *timestamppb.Timestamp) *backend.HistoryEvent {
		return &backend.HistoryEvent{
			EventId: timerID, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_TimerCreated{TimerCreated: &protos.TimerCreatedEvent{FireAt: at}},
		}
	}
	fired := func(at *timestamppb.Timestamp) *backend.HistoryEvent {
		return &backend.HistoryEvent{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_TimerFired{TimerFired: &protos.TimerFiredEvent{TimerId: timerID, FireAt: at}},
		}
	}

	tests := map[string]struct {
		cached []*backend.HistoryEvent
		// stored is the history in the store; nil means the cached one.
		stored    []*backend.HistoryEvent
		firingAt  *timestamppb.Timestamp
		expDriven bool
		expRetry  bool
	}{
		"a firing of the timer history waits on drives a turn": {
			cached: with(created(fireAt)), firingAt: fireAt, expDriven: true,
		},
		"a firing of a timer with no fire time is matched by ID": {
			cached: with(created(nil)), firingAt: fireAt, expDriven: true,
		},
		"a firing due at another time than the timer is dropped": {
			cached: with(created(fireAt)), firingAt: earlier,
		},
		"a firing of a timer history has not created is dropped": {
			cached: base, firingAt: earlier,
		},
		"a firing of a timer that has already fired is dropped": {
			cached: with(created(fireAt), fired(fireAt)), firingAt: fireAt,
		},
		"a drop judged on a stale cache is retried, not acked": {
			cached: base, stored: with(created(earlier)), firingAt: earlier, expRetry: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stored, storedETag := test.cached, "meta-v1"
			if test.stored != nil {
				stored, storedETag = test.stored, "meta-v2"
			}

			var bulkGets atomic.Int32
			var driven []*backend.HistoryEvent
			fact, err := New(t.Context(), Options{
				AppID:             "testapp",
				WorkflowActorType: "workflow",
				ActivityActorType: "activity",
				ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
				Scheduler: func(_ context.Context, wi *backend.WorkflowWorkItem) error {
					driven = wi.NewEvents
					wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
					return nil
				},
				Actors: fake.New().WithState(func(context.Context) (actorstate.Interface, error) {
					return etagStore(t, storedETag, 1, stored, nil, &bulkGets), nil
				}),
			})
			require.NoError(t, err)

			o := fact.GetOrCreate(instanceID).(*orchestrator)
			o.state = cachedWithETag(test.cached, "meta-v1")
			o.primeCachedState(o.state, nil)

			data, err := anypb.New(&backend.DurableTimer{TimerEvent: fired(test.firingAt), Generation: o.state.Generation})
			require.NoError(t, err)
			completed, err := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: timerReminderName(timerID), Data: data})
			assert.Equal(t, todo.RunCompletedFalse, completed)

			switch {
			case test.expDriven:
				require.Error(t, err, "the abandoned turn keeps the reminder")
				require.Len(t, driven, 1)
				assert.Equal(t, timerID, driven[0].GetTimerFired().GetTimerId())
			case test.expRetry:
				require.Error(t, err)
				assert.True(t, wferrors.IsRecoverable(err), "a stale cache must be retried: %v", err)
				assert.Nil(t, driven, "no turn may run on the stale cache")
			default:
				require.NoError(t, err, "the firing must be acked")
				assert.Nil(t, driven, "a dropped firing must not reach a turn")
			}
		})
	}
}
