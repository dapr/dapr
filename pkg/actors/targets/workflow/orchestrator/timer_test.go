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
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/fake"
	actorreminders "github.com/dapr/dapr/pkg/actors/reminders"
	remindersfake "github.com/dapr/dapr/pkg/actors/reminders/fake"
	actorstate "github.com/dapr/dapr/pkg/actors/state"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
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

// timerStore is one state store shared by every orchestrator built on it, as
// the hosts of one app share theirs. The metadata row's ETag is its version,
// and a save presenting another ETag fails as a store would. The first save
// can be held, to stand for one still in flight on another host.
type timerStore struct {
	lock    sync.Mutex
	rows    map[string][]byte
	version int

	// metaGets counts reads of the metadata row alone: a load reads it once,
	// and so does a probe of a cached state.
	metaGets atomic.Int32
	// historyLoads counts bulk reads of history rows.
	historyLoads atomic.Int32

	// hold, when non-nil, holds the first save until it is closed; held is
	// closed when that save is held.
	hold     chan struct{}
	held     chan struct{}
	heldOnce sync.Once
	// peerSaves, when set, makes the next write find the row moved on, as
	// when a peer's save lands between a read and that write.
	peerSaves atomic.Bool
	// noETags makes the store serve no ETags.
	noETags bool
}

func newTimerStore(t *testing.T, generation uint64, history []*backend.HistoryEvent) *timerStore {
	t.Helper()
	s := &timerStore{rows: make(map[string][]byte), version: 1}
	if history == nil {
		return s
	}
	state := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"})
	for _, e := range history {
		state.AddToHistory(e)
	}
	state.Generation = generation
	req, err := state.GetSaveRequest("x")
	require.NoError(t, err)
	require.NoError(t, applyToStore(s.rows, req))
	return s
}

func (s *timerStore) currentVersion() int {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.version
}

func (s *timerStore) etag() *string {
	if s.noETags {
		return nil
	}
	etag := strconv.Itoa(s.version)
	return &etag
}

func (s *timerStore) fake() *statefake.Fake {
	return statefake.New().
		WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
			s.lock.Lock()
			defer s.lock.Unlock()
			if req.Key == wfenginestate.MetadataKey {
				s.metaGets.Add(1)
			}
			data, ok := s.rows[req.Key]
			if !ok {
				return &actorapi.StateResponse{}, nil
			}
			return &actorapi.StateResponse{Data: data, ETag: s.etag()}, nil
		}).
		WithGetBulkFn(func(_ context.Context, req *actorapi.GetBulkStateRequest, _ bool) (actorapi.BulkStateResponse, error) {
			s.lock.Lock()
			defer s.lock.Unlock()
			res := make(actorapi.BulkStateResponse, len(req.Keys))
			history := false
			for _, k := range req.Keys {
				history = history || strings.HasPrefix(k, "history-")
				if data, ok := s.rows[k]; ok {
					res[k] = actorapi.BulkStateEntry{Data: data, ETag: s.etag()}
				}
			}
			if history {
				s.historyLoads.Add(1)
			}
			return res, nil
		}).
		WithTransactionalStateOperationFn(func(ctx context.Context, _ bool, req *actorapi.TransactionalRequest, _ bool) error {
			if s.hold != nil {
				first := false
				s.heldOnce.Do(func() { close(s.held); first = true })
				if first {
					select {
					case <-s.hold:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			s.lock.Lock()
			defer s.lock.Unlock()
			if s.peerSaves.CompareAndSwap(true, false) {
				s.version++
			}
			for _, op := range req.Operations {
				if u, ok := op.Request.(actorapi.TransactionalUpsert); ok && u.Key == wfenginestate.MetadataKey && u.ETag != nil && s.etag() != nil && *u.ETag != *s.etag() {
					return errors.New("etag mismatch")
				}
			}
			if err := applyToStore(s.rows, req); err != nil {
				return err
			}
			s.version++
			return nil
		})
}

// timerHost is one daprd's orchestrator for an instance, on a shared store.
type timerHost struct {
	orch *orchestrator

	lock    sync.Mutex
	creates []*actorapi.CreateReminderRequest
	driven  [][]*backend.HistoryEvent
	// createErr, when set, fails every reminder create.
	createErr error
}

// newTimerHost builds a host whose engine runs turn, or abandons every turn
// when turn is nil.
func newTimerHost(t *testing.T, instanceID string, store *timerStore, turn func(*backend.WorkflowWorkItem)) *timerHost {
	t.Helper()
	h := new(timerHost)
	reminders := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
		h.lock.Lock()
		defer h.lock.Unlock()
		if h.createErr != nil {
			return h.createErr
		}
		h.creates = append(h.creates, req)
		return nil
	})
	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Scheduler: func(_ context.Context, wi *backend.WorkflowWorkItem) error {
			h.lock.Lock()
			h.driven = append(h.driven, wi.NewEvents)
			h.lock.Unlock()
			if turn == nil {
				wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
				return nil
			}
			turn(wi)
			wi.Properties[todo.CallbackChannelProperty].(chan bool) <- true
			return nil
		},
		Actors: fake.New().
			WithState(func(context.Context) (actorstate.Interface, error) { return store.fake(), nil }).
			WithReminders(func(context.Context) (actorreminders.Interface, error) { return reminders, nil }),
	})
	require.NoError(t, err)
	h.orch = fact.GetOrCreate(instanceID).(*orchestrator)
	return h
}

func (h *timerHost) snapshot() ([]*actorapi.CreateReminderRequest, [][]*backend.HistoryEvent) {
	h.lock.Lock()
	defer h.lock.Unlock()
	return slices.Clone(h.creates), slices.Clone(h.driven)
}

// timerFiring returns timer id's reminder, as a turn of generation armed it
// at stamped, due at fireAt.
func timerFiring(t *testing.T, id int32, fireAt, stamped *timestamppb.Timestamp, generation uint64) *actorapi.Reminder {
	t.Helper()
	data, err := anypb.New(&backend.DurableTimer{
		TimerEvent: &backend.HistoryEvent{
			EventId: -1, Timestamp: stamped,
			EventType: &protos.HistoryEvent_TimerFired{TimerFired: &protos.TimerFiredEvent{TimerId: id, FireAt: fireAt}},
		},
		Generation: generation,
	})
	require.NoError(t, err)
	return &actorapi.Reminder{Name: timerReminderName(id), Data: data}
}

// Test_runWorkflow_staleTimerFiring verifies that a timer reminder's firing
// is fed to a turn only when it resolves a timer history is waiting on. A
// firing of a timer history has not created, or has created due at another
// time, is what a turn whose save failed leaves armed, and the turn that runs
// again would otherwise get its new timer completed early. A firing of a
// timer history has not created is refused while the turn that armed it may
// still be saving. A firing due at another time puts the saved timer's
// reminder back before it is acked. Each drop is judged on the stored
// history: a cached one is confirmed first, and a fresh load is not probed
// again.
func Test_runWorkflow_staleTimerFiring(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-stale-timer-firing"
	const timerID int32 = 0
	const generation uint64 = 1
	fireAt := timestamppb.New(time.Now().Add(time.Hour))
	earlier := timestamppb.New(fireAt.AsTime().Add(-time.Second))
	later := timestamppb.New(fireAt.AsTime().Add(time.Second))
	// The turn that armed the firing saved long ago, or is saving now.
	armedLongAgo := timestamppb.New(time.Now().Add(-2 * common.SchedulingDurableWindow()))
	armedNow := timestamppb.Now()
	armedFarAhead := timestamppb.New(time.Now().Add(2 * common.SchedulingDurableWindow()))

	base := terminalHistory(instanceID)[:2]
	with := func(events ...*backend.HistoryEvent) []*backend.HistoryEvent {
		return append(slices.Clone(base), events...)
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

	type outcome int
	const (
		driven      outcome = iota // fed to a turn
		acked                      // dropped: nil error, RunCompletedFalse
		gone                       // the instance is gone: RunCompletedTrue
		notDurable                 // refused until its TimerCreated may be saved
		staleCache                 // refused until the cache is reloaded
		rearmFailed                // refused: the saved timer has no reminder yet
	)

	tests := map[string]struct {
		// cached is the history the actor holds; nil means it holds none
		// and loads the stored one.
		cached []*backend.HistoryEvent
		// stored is the history in the store; nil means the cached one, and
		// noRow means the store holds no instance.
		stored []*backend.HistoryEvent
		noRow  bool

		firingAt   *timestamppb.Timestamp
		stamped    *timestamppb.Timestamp
		generation uint64

		exp outcome
		// expRearm is the due time the saved timer's reminder is put back
		// at, or nil when it is not.
		expRearm *timestamppb.Timestamp
		// expMetaGets and expHistoryLoads count the store reads the firing
		// is judged with.
		expMetaGets, expHistoryLoads int32
		// expFenced is whether the metadata row is rewritten before the
		// drop, so a save still in flight elsewhere fails.
		expFenced bool
		// peerSaves lands a peer's save between the judging read and the
		// fence; createFails fails the re-arm.
		peerSaves, createFails bool
		// unsaved puts changes in the cached state that were never saved, as
		// an inbox event appended to the cache and an absorbed certificate.
		unsaved bool
		// noETags makes the store serve no ETags.
		noETags bool
	}{
		"a firing of the timer history waits on drives a turn": {
			cached: with(created(fireAt)), firingAt: fireAt, stamped: armedLongAgo, exp: driven,
		},
		"a firing of a timer with no fire time is matched by ID": {
			cached: with(created(nil)), firingAt: fireAt, stamped: armedLongAgo, exp: driven,
		},
		"a firing due before the saved timer re-arms it and is dropped": {
			cached: with(created(fireAt)), firingAt: earlier, stamped: armedLongAgo,
			exp: acked, expRearm: fireAt, expMetaGets: 1,
		},
		"a firing due after the saved timer re-arms it and is dropped": {
			cached: with(created(fireAt)), firingAt: later, stamped: armedNow,
			exp: acked, expRearm: fireAt, expMetaGets: 1,
		},
		"a firing of a timer that has already fired is dropped": {
			cached: with(created(fireAt), fired(fireAt)), firingAt: fireAt, stamped: armedNow,
			exp: acked, expMetaGets: 1,
		},
		"a firing of a timer not created, armed past the window, is dropped": {
			cached: base, firingAt: earlier, stamped: armedLongAgo, exp: acked, expMetaGets: 2, expFenced: true,
		},
		"a drop whose fence finds a peer's save is retried, not acked": {
			cached: base, firingAt: earlier, stamped: armedLongAgo, peerSaves: true,
			exp: staleCache, expMetaGets: 2,
		},
		"a fence writes back the stored row, not the cache's unsaved changes": {
			cached: base, unsaved: true, firingAt: earlier, stamped: armedLongAgo,
			exp: acked, expMetaGets: 2, expFenced: true,
		},
		"a firing of a timer not created, armed inside the window, is refused": {
			cached: base, firingAt: earlier, stamped: armedNow, exp: notDurable,
		},
		"a firing of a timer not created, stamped past the window ahead, is dropped": {
			cached: base, firingAt: earlier, stamped: armedFarAhead, exp: acked, expMetaGets: 2, expFenced: true,
		},
		"a firing of a newer generation, armed inside the window, is refused": {
			cached: with(created(fireAt)), firingAt: fireAt, stamped: armedNow, generation: generation + 1,
			exp: notDurable,
		},
		"a firing of a newer generation, armed past the window, is dropped": {
			cached: with(created(fireAt)), firingAt: fireAt, stamped: armedLongAgo, generation: generation + 1,
			exp: acked, expMetaGets: 2, expFenced: true,
		},
		"a drop judged on a stale cache is retried, not acked": {
			cached: base, stored: with(created(earlier)), firingAt: earlier, stamped: armedLongAgo,
			exp: staleCache, expMetaGets: 1,
		},
		"a re-arm judged on a stale cache is retried, not re-armed": {
			cached: with(created(earlier)), stored: with(created(fireAt)), firingAt: later, stamped: armedLongAgo,
			exp: staleCache, expMetaGets: 1,
		},
		"a re-arm that fails leaves the firing unacked": {
			cached: with(created(fireAt)), firingAt: earlier, stamped: armedLongAgo, createFails: true,
			exp: rearmFailed, expMetaGets: 1,
		},
		"a drop judged on a fresh load is not probed again": {
			stored: base, firingAt: earlier, stamped: armedLongAgo,
			exp: acked, expMetaGets: 2, expHistoryLoads: 1, expFenced: true,
		},
		"a drop on a store that serves no ETag is not fenced": {
			stored: base, noETags: true, firingAt: earlier, stamped: armedLongAgo,
			exp: acked, expMetaGets: 1, expHistoryLoads: 1,
		},
		"a drop judged on a cache whose instance is gone acks the reminder": {
			cached: base, noRow: true, firingAt: earlier, stamped: armedLongAgo,
			exp: gone, expMetaGets: 1,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stored := test.stored
			if stored == nil {
				stored = test.cached
			}
			if test.noRow {
				stored = nil
			}
			store := newTimerStore(t, generation, stored)
			store.noETags = test.noETags
			if test.stored != nil && test.cached != nil {
				store.version++ // a peer saved since the cache was loaded
			}
			h := newTimerHost(t, instanceID, store, nil)
			if test.createFails {
				h.createErr = status.Error(codes.ResourceExhausted, "scheduler is full")
			}
			store.peerSaves.Store(test.peerSaves)
			if test.cached != nil {
				h.orch.state = cachedWithETag(test.cached, "1")
				h.orch.state.Generation = generation
				h.orch.primeCachedState(h.orch.state, nil)
			}
			if test.unsaved {
				h.orch.state.Inbox = append(h.orch.state.Inbox, &backend.HistoryEvent{
					EventId: -1, Timestamp: timestamppb.Now(),
					EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "unsaved"}},
				})
				h.orch.state.ExternalSigningCertificates = append(h.orch.state.ExternalSigningCertificates, &backend.ExternalSigningCertificate{})
			}

			firingGen := cmp.Or(test.generation, generation)
			version := store.currentVersion()
			store.lock.Lock()
			storedMeta := slices.Clone(store.rows[wfenginestate.MetadataKey])
			store.lock.Unlock()
			completed, err := h.orch.runWorkflow(t.Context(), timerFiring(t, timerID, test.firingAt, test.stamped, firingGen))
			creates, turns := h.snapshot()

			switch test.exp {
			case driven:
				assert.Equal(t, todo.RunCompletedFalse, completed)
				require.Error(t, err, "the abandoned turn keeps the reminder")
				require.Len(t, turns, 1)
				require.Len(t, turns[0], 1)
				assert.Equal(t, timerID, turns[0][0].GetTimerFired().GetTimerId())
			case acked:
				assert.Equal(t, todo.RunCompletedFalse, completed)
				require.NoError(t, err, "the firing must be acked")
				if test.expFenced {
					assert.Nil(t, h.orch.state, "a fence moves the row past the cached ETag")
				}
			case gone:
				assert.Equal(t, todo.RunCompletedTrue, completed)
				require.NoError(t, err)
			case notDurable:
				assert.Equal(t, todo.RunCompletedFalse, completed)
				require.Error(t, err)
				assert.True(t, wferrors.IsRecoverable(err), "%v", err)
				assert.True(t, common.IsSchedulingNotDurable(err), "%v", err)
				assert.Nil(t, h.orch.state, "the retry must read the store again")
			case staleCache:
				assert.Equal(t, todo.RunCompletedFalse, completed)
				require.Error(t, err)
				assert.True(t, wferrors.IsRecoverable(err), "%v", err)
				assert.False(t, common.IsSchedulingNotDurable(err), "%v", err)
				assert.Nil(t, h.orch.state, "the retry must read the store again")
			case rearmFailed:
				assert.Equal(t, todo.RunCompletedFalse, completed)
				require.Error(t, err, "the firing must stay until the timer is re-armed")
				assert.True(t, wferrors.IsRecoverable(err), "%v", err)
				assert.False(t, common.IsSchedulingNotDurable(err), "%v", err)
			}
			if !test.peerSaves {
				fenced := store.currentVersion() != version
				assert.Equal(t, test.expFenced, fenced, "metadata row rewritten")
			}
			if test.exp != driven {
				store.lock.Lock()
				assert.Equal(t, storedMeta, store.rows[wfenginestate.MetadataKey], "the metadata row must be stored as it was")
				store.lock.Unlock()
				assert.Empty(t, turns, "a firing that is not fed to a turn runs none")
				assert.Equal(t, test.expMetaGets, store.metaGets.Load(), "metadata reads")
				assert.Equal(t, test.expHistoryLoads, store.historyLoads.Load(), "history loads")
			}

			if test.expRearm == nil {
				assert.Empty(t, creates, "no reminder may be armed")
				return
			}
			require.Len(t, creates, 1)
			assert.Equal(t, timerReminderName(timerID), creates[0].Name)
			assert.Equal(t, test.expRearm.AsTime().UTC().Format(time.RFC3339Nano), creates[0].DueTime)
			var dt backend.DurableTimer
			require.NoError(t, creates[0].Data.UnmarshalTo(&dt))
			assert.Equal(t, generation, dt.GetGeneration())
			assert.True(t, test.expRearm.AsTime().Equal(dt.GetTimerEvent().GetTimerFired().GetFireAt().AsTime()))

			// The re-armed reminder resolves the saved timer.
			_, err = h.orch.runWorkflow(t.Context(), &actorapi.Reminder{Name: creates[0].Name, Data: creates[0].Data})
			require.Error(t, err, "the abandoned turn keeps the reminder")
			_, turns = h.snapshot()
			require.Len(t, turns, 1, "the re-armed reminder drives a turn")
			assert.True(t, test.expRearm.AsTime().Equal(turns[0][0].GetTimerFired().GetFireAt().AsTime()))
		})
	}
}

// Test_runWorkflow_timerFiringAheadOfItsSave verifies that a firing of a
// timer whose turn is still saving on another host is not acked. Host A runs
// a turn that arms timer 0 and holds its save, as when A loses the actor
// mid-save. The firing reaches host B, whose store shows no TimerCreated yet:
// B must refuse it, not ack it and so delete the only reminder the timer
// has. Once A's save lands, B's retry of the same firing drives a turn.
func Test_runWorkflow_timerFiringAheadOfItsSave(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-timer-ahead-of-save"
	history := terminalHistory(instanceID)[:2]
	store := newTimerStore(t, 0, history)
	store.rows["inbox-000000"], _ = proto.Marshal(&backend.HistoryEvent{
		EventId: -1, Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "go"}},
	})
	meta, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{InboxLength: 1, HistoryLength: uint64(len(history))})
	require.NoError(t, err)
	store.rows[wfenginestate.MetadataKey] = meta
	store.hold, store.held = make(chan struct{}), make(chan struct{})

	fireAt := timestamppb.Now()
	applier := runtimestate.NewApplier("testapp", "default")
	a := newTimerHost(t, instanceID, store, func(wi *backend.WorkflowWorkItem) {
		for _, e := range wi.NewEvents {
			_ = runtimestate.AddEvent(wi.State, e)
		}
		_, aerr := applier.Actions(wi.State, nil, []*protos.WorkflowAction{{
			Id:                 0,
			WorkflowActionType: &protos.WorkflowAction_CreateTimer{CreateTimer: &protos.CreateTimerAction{FireAt: fireAt}},
		}}, nil, nil)
		assert.NoError(t, aerr)
	})
	b := newTimerHost(t, instanceID, store, nil)

	turnA := make(chan error, 1)
	go func() {
		_, aerr := a.orch.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-go"})
		turnA <- aerr
	}()
	select {
	case <-store.held:
	case <-t.Context().Done():
		require.FailNow(t, "host A's save was never held")
	}
	creates, _ := a.snapshot()
	require.Len(t, creates, 1, "host A arms the timer before it saves")
	firing := &actorapi.Reminder{Name: creates[0].Name, Data: creates[0].Data}

	completed, err := b.orch.runWorkflow(t.Context(), firing)
	require.Error(t, err, "the firing must not be acked while its timer's save is in flight")
	assert.True(t, common.IsSchedulingNotDurable(err), "%v", err)
	assert.Equal(t, todo.RunCompletedFalse, completed)
	_, turns := b.snapshot()
	assert.Empty(t, turns)

	close(store.hold)
	require.NoError(t, <-turnA)

	_, err = b.orch.runWorkflow(t.Context(), firing)
	require.Error(t, err, "the abandoned turn keeps the reminder")
	_, turns = b.snapshot()
	require.Len(t, turns, 1, "the retried firing drives a turn once the timer is saved")
	require.Len(t, turns[0], 1)
	assert.Equal(t, int32(0), turns[0][0].GetTimerFired().GetTimerId())
}

// Test_runWorkflow_timerFiringPastWindowFencesItsSave verifies that a firing
// dropped past the window cannot strand a timer whose save is still in
// flight. Host A runs a turn that arms timer 0 and holds its save, as when a
// slow scheduler delays the save past the window and A loses the actor
// mid-save. Host B gets the firing, judges it past the window and drops it,
// but first rewrites the metadata row, so A's save fails its ETag check and
// records no TimerCreated without a reminder. A's turn stays in the inbox
// to run again and re-arm the timer.
func Test_runWorkflow_timerFiringPastWindowFencesItsSave(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-timer-past-window-fence"
	history := terminalHistory(instanceID)[:2]
	store := newTimerStore(t, 0, history)
	store.rows["inbox-000000"], _ = proto.Marshal(&backend.HistoryEvent{
		EventId: -1, Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "go"}},
	})
	meta, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{InboxLength: 1, HistoryLength: uint64(len(history))})
	require.NoError(t, err)
	store.rows[wfenginestate.MetadataKey] = meta
	store.hold, store.held = make(chan struct{}), make(chan struct{})

	fireAt := timestamppb.Now()
	applier := runtimestate.NewApplier("testapp", "default")
	a := newTimerHost(t, instanceID, store, func(wi *backend.WorkflowWorkItem) {
		for _, e := range wi.NewEvents {
			_ = runtimestate.AddEvent(wi.State, e)
		}
		_, aerr := applier.Actions(wi.State, nil, []*protos.WorkflowAction{{
			Id:                 0,
			WorkflowActionType: &protos.WorkflowAction_CreateTimer{CreateTimer: &protos.CreateTimerAction{FireAt: fireAt}},
		}}, nil, nil)
		assert.NoError(t, aerr)
	})
	b := newTimerHost(t, instanceID, store, nil)

	turnA := make(chan error, 1)
	go func() {
		_, aerr := a.orch.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-go"})
		turnA <- aerr
	}()
	select {
	case <-store.held:
	case <-t.Context().Done():
		require.FailNow(t, "host A's save was never held")
	}
	creates, _ := a.snapshot()
	require.Len(t, creates, 1, "host A arms the timer before it saves")

	// The firing as it reaches B once the window has passed.
	var dt backend.DurableTimer
	require.NoError(t, creates[0].Data.UnmarshalTo(&dt))
	dt.TimerEvent.Timestamp = timestamppb.New(time.Now().Add(-2 * common.SchedulingDurableWindow()))
	data, err := anypb.New(&dt)
	require.NoError(t, err)

	completed, err := b.orch.runWorkflow(t.Context(), &actorapi.Reminder{Name: creates[0].Name, Data: data})
	require.NoError(t, err, "a firing past the window is dropped")
	assert.Equal(t, todo.RunCompletedFalse, completed)
	_, turns := b.snapshot()
	assert.Empty(t, turns)

	close(store.hold)
	require.Error(t, <-turnA, "host A's save must fail its ETag check")

	store.lock.Lock()
	defer store.lock.Unlock()
	var stored backend.BackendWorkflowStateMetadata
	require.NoError(t, proto.Unmarshal(store.rows[wfenginestate.MetadataKey], &stored))
	assert.Equal(t, uint64(len(history)), stored.GetHistoryLength(), "no TimerCreated may be saved")
	assert.Equal(t, uint64(1), stored.GetInboxLength(), "the event A's turn ran on waits to run again")
	assert.Contains(t, store.rows, "inbox-000000")
}
