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
	"net/http"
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
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/fake"
	actorreminders "github.com/dapr/dapr/pkg/actors/reminders"
	remindersfake "github.com/dapr/dapr/pkg/actors/reminders/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	actorstate "github.com/dapr/dapr/pkg/actors/state"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/dedup"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/messages"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/signing"
	"github.com/dapr/dapr/pkg/config"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
	"github.com/dapr/kit/ptr"
)

// Test_savePartialDispatch_keepsSentEvents pins that a turn saved after a
// failed dispatch keeps the EventSent in history and records it in the
// outbox: the retried turn replays it and does not send it again, and a
// turn that also completed the workflow is not retried at all.
func Test_savePartialDispatch_keepsSentEvents(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T, createErr error) (*orchestrator, *wfenginestate.State, *backend.WorkflowRuntimeState, *[]string, *[]string) {
		var saved, created []string
		fakeState := statefake.New().
			WithTransactionalStateOperationFn(func(_ context.Context, _ bool, req *actorapi.TransactionalRequest, _ bool) error {
				for _, op := range req.Operations {
					if u, ok := op.Request.(actorapi.TransactionalUpsert); ok {
						saved = append(saved, u.Key)
					}
				}
				return nil
			})
		// The arm retries until the orchestrator's context ends, so a failing
		// create ends it.
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		reminders := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
			created = append(created, req.Name)
			if createErr != nil {
				cancel()
			}
			return createErr
		})
		fact, err := New(ctx, Options{
			AppID:             "testapp",
			WorkflowActorType: "workflow",
			ActivityActorType: "activity",
			ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
			Actors: fake.New().
				WithReminders(func(context.Context) (actorreminders.Interface, error) { return reminders, nil }).
				WithState(func(context.Context) (actorstate.Interface, error) { return fakeState, nil }),
		})
		require.NoError(t, err)
		o := fact.GetOrCreate("wf-1").(*orchestrator)

		st := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"})
		rs := &backend.WorkflowRuntimeState{NewEvents: []*backend.HistoryEvent{
			{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}},
			{EventId: 0, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_EventSent{EventSent: &protos.EventSentEvent{InstanceId: "b", Name: "ping"}}},
		}}
		// No background delivery: the test reads the state without the turn lock.
		o.outboxBusy.Store(true)
		return o, st, rs, &saved, &created
	}

	t.Run("the sent event is saved in the outbox after arming event-notify", func(t *testing.T) {
		o, st, rs, saved, created := setup(t, nil)
		err := o.savePartialDispatch(t.Context(), st, rs, nil, messages.DispatchResult{}, messages.DispatchResult{}, errors.New("dispatch failed"))
		require.Error(t, err)

		assert.Equal(t, []string{reminderNameEventNotify}, *created)
		assert.True(t, st.HasOutbox())
		require.Len(t, st.History, 2)
		assert.NotNil(t, st.History[1].GetEventSent())
		assert.Contains(t, *saved, "send-event-outbox")
		assert.True(t, o.outboxKicked.Load(), "the save asks for a delivery")
	})

	t.Run("a failed arm saves nothing and drops the cached runtime state", func(t *testing.T) {
		o, st, rs, saved, _ := setup(t, errors.New("scheduler unavailable"))
		o.rstate = rs
		err := o.savePartialDispatch(t.Context(), st, rs, nil, messages.DispatchResult{}, messages.DispatchResult{}, errors.New("dispatch failed"))
		require.ErrorContains(t, err, "event-notify")

		assert.Empty(t, *saved)
		assert.False(t, st.HasOutbox())
		assert.Nil(t, o.rstate)
	})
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
	err = o.InvokeReminder(t.Context(), &actorapi.Reminder{Name: reminderNameEventNotify})
	require.ErrorContains(t, err, "outbox delivery already running")
	// The scheduler retries a FailedPrecondition without an error log.
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.True(t, o.outboxBusy.Load(), "the running delivery keeps the guard")
}

// Test_staleTurnDuplicate_sentEvent pins that a turn re-creating a committed
// EventSent is rejected: saving it would put the event in the outbox twice.
func Test_staleTurnDuplicate_sentEvent(t *testing.T) {
	t.Parallel()

	sent := func() *backend.HistoryEvent {
		return &backend.HistoryEvent{EventId: 1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_EventSent{EventSent: &protos.EventSentEvent{InstanceId: "b", Name: "ping"}}}
	}
	st := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"})
	st.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{NewEvents: []*backend.HistoryEvent{sent()}})

	kind, id, stale := staleTurnDuplicate(st, &backend.WorkflowRuntimeState{NewEvents: []*backend.HistoryEvent{sent()}})
	assert.True(t, stale)
	assert.Equal(t, "send", kind)
	assert.Equal(t, int32(1), id)
}

// Test_snapshotOutbox_reloadsAnEmptyCache pins that a cached empty outbox is
// reloaded: another host may have saved sends since, and acking the
// event-notify reminder off the cache would leave them with no trigger.
func Test_snapshotOutbox_reloadsAnEmptyCache(t *testing.T) {
	t.Parallel()

	rows := map[string][]byte{}
	store := statefake.New().
		WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
			return &actorapi.StateResponse{Data: rows[req.Key]}, nil
		}).
		WithGetBulkFn(func(_ context.Context, req *actorapi.GetBulkStateRequest, _ bool) (actorapi.BulkStateResponse, error) {
			res := actorapi.BulkStateResponse{}
			for _, k := range req.Keys {
				if v, ok := rows[k]; ok {
					res[k] = actorapi.BulkStateEntry{Data: v}
				}
			}
			return res, nil
		})
	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors: fake.New().
			WithReminders(func(context.Context) (actorreminders.Interface, error) { return remindersfake.New(), nil }).
			WithState(func(context.Context) (actorstate.Interface, error) { return store, nil }),
	})
	require.NoError(t, err)
	o := fact.GetOrCreate("wf-1").(*orchestrator)

	opts := wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"}
	started := &backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}}

	// What another host saved: a turn that sent an event.
	other := wfenginestate.NewState(opts)
	other.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{NewEvents: []*backend.HistoryEvent{
		started,
		{EventId: 0, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_EventSent{EventSent: &protos.EventSentEvent{InstanceId: "b", Name: "ping"}}},
	}})
	req, err := other.GetSaveRequest("wf-1")
	require.NoError(t, err)
	for _, op := range req.Operations {
		if u, ok := op.Request.(actorapi.TransactionalUpsert); ok {
			rows[u.Key] = u.Value.([]byte)
		}
	}

	// What this host cached before that turn.
	cached := wfenginestate.NewState(opts)
	cached.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{NewEvents: []*backend.HistoryEvent{started}})
	o.state = cached

	sent, _, err := o.snapshotOutbox(t.Context(), false)
	require.NoError(t, err)
	require.Len(t, sent, 1)
	assert.Equal(t, "ping", sent[0].GetEventSent().GetName())
}

// Test_eventNotify_fenceAndDelete pins the two ends of the event-notify
// reminder. A delivery after a turn's save deletes it once the outbox is
// empty, so it fires only when a delivery did not finish. When it fires and
// finds the outbox empty, it saves the state back under the metadata ETag
// before it is acked, so a turn save still in flight from a previous host
// fails instead of landing sends nothing would deliver.
func Test_eventNotify_fenceAndDelete(t *testing.T) {
	t.Parallel()

	etag := "1"
	newOrch := func(t *testing.T, withSend bool, saveErr error) (*orchestrator, *[]actorapi.TransactionalOperation, *[]string) {
		t.Helper()
		opts := wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"}
		events := []*backend.HistoryEvent{{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}}}
		if withSend {
			events = append(events, &backend.HistoryEvent{EventId: 0, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_EventSent{EventSent: &protos.EventSentEvent{InstanceId: "b", Name: "ping"}}})
		}
		st := wfenginestate.NewState(opts)
		st.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{NewEvents: events})
		req, err := st.GetSaveRequest("wf-1")
		require.NoError(t, err)
		rows := map[string][]byte{}
		for _, op := range req.Operations {
			if u, ok := op.Request.(actorapi.TransactionalUpsert); ok {
				rows[u.Key] = u.Value.([]byte)
			}
		}

		var ops []actorapi.TransactionalOperation
		var deleted []string
		store := statefake.New().
			WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
				return &actorapi.StateResponse{Data: rows[req.Key], ETag: &etag}, nil
			}).
			WithGetBulkFn(func(_ context.Context, req *actorapi.GetBulkStateRequest, _ bool) (actorapi.BulkStateResponse, error) {
				res := actorapi.BulkStateResponse{}
				for _, k := range req.Keys {
					if v, ok := rows[k]; ok {
						res[k] = actorapi.BulkStateEntry{Data: v, ETag: &etag}
					}
				}
				return res, nil
			}).
			WithTransactionalStateOperationFn(func(_ context.Context, _ bool, req *actorapi.TransactionalRequest, _ bool) error {
				ops = append(ops, req.Operations...)
				return saveErr
			})
		rems := remindersfake.New().WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
			deleted = append(deleted, req.Name)
			return nil
		})
		rt := routerfake.New().WithCallFn(func(context.Context, *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: http.StatusOK}}, nil
		})
		fact, err := New(t.Context(), Options{
			AppID:             "testapp",
			WorkflowActorType: "workflow",
			ActivityActorType: "activity",
			ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
			Actors: fake.New().
				WithReminders(func(context.Context) (actorreminders.Interface, error) { return rems, nil }).
				WithRouter(func(context.Context) (router.Interface, error) { return rt, nil }).
				WithState(func(context.Context) (actorstate.Interface, error) { return store, nil }),
		})
		require.NoError(t, err)
		return fact.GetOrCreate("wf-1").(*orchestrator), &ops, &deleted
	}

	t.Run("a delivery after a save deletes the reminder once the outbox is empty", func(t *testing.T) {
		t.Parallel()
		o, _, deleted := newOrch(t, true, nil)
		require.NoError(t, o.drainOutbox(t.Context(), false))
		assert.Equal(t, []string{reminderNameEventNotify}, *deleted)
	})

	t.Run("the reminder does not delete itself", func(t *testing.T) {
		t.Parallel()
		o, _, deleted := newOrch(t, true, nil)
		require.NoError(t, o.drainOutbox(t.Context(), true))
		assert.Empty(t, *deleted)
	})

	t.Run("the reminder saves an empty outbox under the metadata ETag", func(t *testing.T) {
		t.Parallel()
		o, ops, _ := newOrch(t, false, nil)
		require.NoError(t, o.InvokeReminder(t.Context(), &actorapi.Reminder{Name: reminderNameEventNotify}))
		var fenced bool
		for _, op := range *ops {
			if u, ok := op.Request.(actorapi.TransactionalUpsert); ok && u.Key == wfenginestate.MetadataKey {
				require.NotNil(t, u.ETag)
				assert.Equal(t, etag, *u.ETag)
				fenced = true
			}
		}
		assert.True(t, fenced)
	})

	t.Run("the reminder is not acked when that save fails", func(t *testing.T) {
		t.Parallel()
		o, _, _ := newOrch(t, false, errors.New("etag mismatch"))
		require.Error(t, o.InvokeReminder(t.Context(), &actorapi.Reminder{Name: reminderNameEventNotify}))
	})
}

// Test_owedSends_holdPurgeAndRecreate pins that a workflow with sent events
// still owed is not purged, retention included, nor recreated, that a refused
// purge keeps the actor active whatever refused it, and that delivering the
// last one arms retention again.
func Test_owedSends_holdPurgeAndRecreate(t *testing.T) {
	t.Parallel()

	etag := "1"
	newOrch := func(t *testing.T, failRefresh, running bool) (*orchestrator, *[]string) {
		t.Helper()
		opts := wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"}
		st := wfenginestate.NewState(opts)
		events := []*backend.HistoryEvent{
			{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}},
			{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{Name: "sender"}}},
			{EventId: 0, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_EventSent{EventSent: &protos.EventSentEvent{InstanceId: "b", Name: "ping"}}},
		}
		if !running {
			events = append(events, &backend.HistoryEvent{EventId: 1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_ExecutionCompleted{ExecutionCompleted: &protos.ExecutionCompletedEvent{WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED}}})
		}
		st.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{NewEvents: events})
		req, err := st.GetSaveRequest("wf-1")
		require.NoError(t, err)
		rows := map[string][]byte{}
		for _, op := range req.Operations {
			if u, ok := op.Request.(actorapi.TransactionalUpsert); ok {
				rows[u.Key] = u.Value.([]byte)
			}
		}

		var created []string
		var saved atomic.Bool
		store := statefake.New().
			WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
				if failRefresh && saved.Load() {
					return nil, errors.New("refresh failed")
				}
				return &actorapi.StateResponse{Data: rows[req.Key], ETag: &etag}, nil
			}).
			WithGetBulkFn(func(_ context.Context, req *actorapi.GetBulkStateRequest, _ bool) (actorapi.BulkStateResponse, error) {
				res := actorapi.BulkStateResponse{}
				for _, k := range req.Keys {
					if v, ok := rows[k]; ok {
						res[k] = actorapi.BulkStateEntry{Data: v, ETag: &etag}
					}
				}
				return res, nil
			}).
			WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
				saved.Store(true)
				return nil
			})
		rems := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
			created = append(created, req.Name)
			return nil
		})
		rt := routerfake.New().WithCallFn(func(context.Context, *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: http.StatusOK}}, nil
		})
		retention := time.Hour
		fact, err := New(t.Context(), Options{
			AppID:              "testapp",
			WorkflowActorType:  "workflow",
			ActivityActorType:  "activity",
			RetentionActorType: "retentioner",
			RetentionPolicy:    &config.WorkflowStateRetentionPolicy{AnyTerminal: &retention},
			ActorTypeBuilder:   common.NewActorTypeBuilder("default"),
			Actors: fake.New().
				WithReminders(func(context.Context) (actorreminders.Interface, error) { return rems, nil }).
				WithRouter(func(context.Context) (router.Interface, error) { return rt, nil }).
				WithState(func(context.Context) (actorstate.Interface, error) { return store, nil }),
		})
		require.NoError(t, err)
		return fact.GetOrCreate("wf-1").(*orchestrator), &created
	}

	t.Run("a retention purge waits and keeps the actor active", func(t *testing.T) {
		t.Parallel()
		o, _ := newOrch(t, false, false)
		err := o.purgeWorkflowState(t.Context(), map[string]*internalsv1pb.ListStringValue{
			todo.MetadataPurgeRetentionCall: {Values: []string{"true"}},
		})
		require.ErrorIs(t, err, api.ErrNotCompleted)
		require.ErrorContains(t, err, "1 sent event(s) are not delivered yet")
		assert.Never(t, o.isRetired, 200*time.Millisecond, 10*time.Millisecond)
	})

	t.Run("a recursive purge of a completed sender names the owed events", func(t *testing.T) {
		t.Parallel()
		o, _ := newOrch(t, false, false)
		_, err := o.recursivePurgeWorkflowState(t.Context(), nil)
		require.ErrorIs(t, err, api.ErrNotCompleted)
		require.ErrorContains(t, err, "1 sent event(s) are not delivered yet")
		assert.Never(t, o.isRetired, 200*time.Millisecond, 10*time.Millisecond)
	})

	t.Run("a purge of a running sender keeps the actor active", func(t *testing.T) {
		t.Parallel()
		o, _ := newOrch(t, false, true)
		err := o.purgeWorkflowState(t.Context(), nil)
		require.ErrorIs(t, err, api.ErrNotCompleted)
		assert.Never(t, o.isRetired, 200*time.Millisecond, 10*time.Millisecond)
	})

	t.Run("a recursive purge of a running sender keeps the actor active", func(t *testing.T) {
		t.Parallel()
		o, _ := newOrch(t, false, true)
		_, err := o.recursivePurgeWorkflowState(t.Context(), nil)
		require.ErrorIs(t, err, api.ErrNotCompleted)
		assert.Never(t, o.isRetired, 200*time.Millisecond, 10*time.Millisecond)
	})

	t.Run("a recursive purge from a workflow that is not its parent keeps the actor active", func(t *testing.T) {
		t.Parallel()
		o, _ := newOrch(t, false, false)
		_, err := o.recursivePurgeWorkflowState(t.Context(), map[string]*internalsv1pb.ListStringValue{
			todo.MetadataSenderInstanceID: {Values: []string{"stranger"}},
		})
		require.ErrorIs(t, err, api.ErrInstanceNotFound)
		assert.Never(t, o.isRetired, 200*time.Millisecond, 10*time.Millisecond)
	})

	t.Run("a rerun of a sender that owes events keeps the actor active", func(t *testing.T) {
		t.Parallel()
		o, _ := newOrch(t, false, false)
		data, err := proto.Marshal(&backend.RerunWorkflowFromEventRequest{
			SourceInstanceID: "wf-1",
			NewInstanceID:    new("wf-2"),
		})
		require.NoError(t, err)
		_, _ = o.forkWorkflowHistory(t.Context(), data, nil)
		assert.Never(t, o.isRetired, 200*time.Millisecond, 10*time.Millisecond)
	})

	t.Run("a recreate is refused as retryable", func(t *testing.T) {
		t.Parallel()
		o, _ := newOrch(t, false, false)
		state, _, err := o.loadInternalState(t.Context())
		require.NoError(t, err)
		start := &backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
			Name:             "sender",
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "wf-1", ExecutionId: wrapperspb.String("exec-2")},
		}}}
		err = o.createIfCompleted(t.Context(), o.rstate, state, start, nil, false)
		assert.Equal(t, codes.Aborted, status.Code(err), err)
	})

	t.Run("delivering the last owed send arms retention again", func(t *testing.T) {
		t.Parallel()
		o, created := newOrch(t, false, false)
		require.NoError(t, o.drainOutbox(t.Context(), false))
		assert.Contains(t, *created, retentionReminderName)
	})

	t.Run("retention is armed again when the refresh after the save fails", func(t *testing.T) {
		t.Parallel()
		o, created := newOrch(t, true, false)
		require.NoError(t, o.drainOutbox(t.Context(), false))
		assert.Contains(t, *created, retentionReminderName)
	})
}

// newDrainOrch returns an orchestrator whose stored outbox holds sends, and
// whose target calls go to call.
func newDrainOrch(t *testing.T, sends []*backend.HistoryEvent, call func(*internalsv1pb.InternalInvokeRequest) error) *orchestrator {
	t.Helper()
	etag := "1"
	st := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"})
	st.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{NewEvents: append([]*backend.HistoryEvent{
		{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}},
	}, sends...)})
	req, err := st.GetSaveRequest("wf-1")
	require.NoError(t, err)
	rows := map[string][]byte{}
	for _, op := range req.Operations {
		if u, ok := op.Request.(actorapi.TransactionalUpsert); ok {
			rows[u.Key] = u.Value.([]byte)
		}
	}
	store := statefake.New().
		WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
			return &actorapi.StateResponse{Data: rows[req.Key], ETag: &etag}, nil
		}).
		WithGetBulkFn(func(_ context.Context, req *actorapi.GetBulkStateRequest, _ bool) (actorapi.BulkStateResponse, error) {
			res := actorapi.BulkStateResponse{}
			for _, k := range req.Keys {
				if v, ok := rows[k]; ok {
					res[k] = actorapi.BulkStateEntry{Data: v, ETag: &etag}
				}
			}
			return res, nil
		}).
		WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
			return nil
		})
	rt := routerfake.New().WithCallFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
		if cerr := call(req); cerr != nil {
			return nil, cerr
		}
		return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{Code: http.StatusOK}}, nil
	})
	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors: fake.New().
			WithReminders(func(context.Context) (actorreminders.Interface, error) { return remindersfake.New(), nil }).
			WithRouter(func(context.Context) (router.Interface, error) { return rt, nil }).
			WithState(func(context.Context) (actorstate.Interface, error) { return store, nil }),
	})
	require.NoError(t, err)
	return fact.GetOrCreate("wf-1").(*orchestrator)
}

func sentTo(id int32, target, name string, router *protos.TaskRouter) *backend.HistoryEvent {
	return &backend.HistoryEvent{
		EventId: id, Timestamp: timestamppb.Now(), Router: router,
		EventType: &protos.HistoryEvent_EventSent{EventSent: &protos.EventSentEvent{InstanceId: target, Name: name}},
	}
}

// Test_drainOutbox_keepsOrderPerTarget pins that a target whose delivery
// failed gets none of its later events in the same pass, while other targets
// still get theirs. A send that names this app is the same target as one
// that names no app.
func Test_drainOutbox_keepsOrderPerTarget(t *testing.T) {
	t.Parallel()

	for name, stopRouter := range map[string]*protos.TaskRouter{
		"no target app":        nil,
		"this app, explicitly": {SourceAppID: "testapp", TargetAppID: ptr.Of("testapp")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls []string
			o := newDrainOrch(t, []*backend.HistoryEvent{
				sentTo(0, "b", "start", nil),
				sentTo(1, "c", "other", nil),
				sentTo(2, "b", "stop", stopRouter),
			}, func(req *internalsv1pb.InternalInvokeRequest) error {
				calls = append(calls, req.GetActor().GetActorId())
				if req.GetActor().GetActorId() == "b" {
					return errors.New("target b unavailable")
				}
				return nil
			})

			require.Error(t, o.drainOutbox(t.Context(), true))
			assert.Equal(t, []string{"b", "c"}, calls, "stop must not reach b before start")
			require.NotNil(t, o.state)
			owed := o.state.Outbox()
			require.Len(t, owed, 2)
			assert.Equal(t, "start", owed[0].GetEventSent().GetName())
			assert.Equal(t, "stop", owed[1].GetEventSent().GetName())
		})
	}
}

// Test_drainOutbox_redeliveryIsDuplicate pins that a delivery carries the
// EventSent timestamp, so the target drops a redelivery of the same event.
func Test_drainOutbox_redeliveryIsDuplicate(t *testing.T) {
	t.Parallel()

	send := sentTo(0, "b", "start", nil)
	send.Timestamp = timestamppb.New(time.Now().Add(-time.Hour))
	var delivered []*backend.HistoryEvent
	o := newDrainOrch(t, []*backend.HistoryEvent{send}, func(req *internalsv1pb.InternalInvokeRequest) error {
		var e backend.HistoryEvent
		require.NoError(t, proto.Unmarshal(req.GetMessage().GetData().GetValue(), &e))
		delivered = append(delivered, &e)
		if len(delivered) == 1 {
			// The target stored the event, but the sender saw a failure.
			return errors.New("connection reset")
		}
		return nil
	})

	require.Error(t, o.drainOutbox(t.Context(), true))
	require.NoError(t, o.drainOutbox(t.Context(), true))
	require.Len(t, delivered, 2)
	assert.True(t, proto.Equal(send.GetTimestamp(), delivered[0].GetTimestamp()))
	assert.True(t, dedup.IsDuplicateExternalEvent(delivered[1], nil, delivered[:1]))
}

// Test_abandonedContinueAsNew_holdsOwedSends pins that a work item the
// engine abandons after a ContinueAsNew does not save the new generation
// while sends are owed: that save would replace the history the outbox points
// into. The turn is held for its reminder to retry, as on the completed path.
func Test_abandonedContinueAsNew_holdsOwedSends(t *testing.T) {
	t.Parallel()

	start := &backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
		Name: "sender", WorkflowInstance: &protos.WorkflowInstance{InstanceId: "wf-1", ExecutionId: wrapperspb.String("exec-1")},
	}}}
	history := []*backend.HistoryEvent{
		{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}},
		start,
		sentTo(0, "b", "start", nil),
	}
	st := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"})
	st.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{NewEvents: history})
	st.AddToInbox(&backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "go"}}})
	require.True(t, st.HasOutbox())

	// The stored rows are what the delivery the turn starts reads.
	req, err := st.GetSaveRequest("wf-1")
	require.NoError(t, err)
	etag := "1"
	rows := map[string][]byte{}
	for _, op := range req.Operations {
		if u, ok := op.Request.(actorapi.TransactionalUpsert); ok {
			rows[u.Key] = u.Value.([]byte)
		}
	}
	var saves atomic.Int32
	var mu sync.Mutex
	var created []string
	store := statefake.New().
		WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
			return &actorapi.StateResponse{Data: rows[req.Key], ETag: &etag}, nil
		}).
		WithGetBulkFn(func(_ context.Context, req *actorapi.GetBulkStateRequest, _ bool) (actorapi.BulkStateResponse, error) {
			res := actorapi.BulkStateResponse{}
			for _, k := range req.Keys {
				if v, ok := rows[k]; ok {
					res[k] = actorapi.BulkStateEntry{Data: v, ETag: &etag}
				}
			}
			return res, nil
		}).
		WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
			saves.Add(1)
			return nil
		})
	rt := routerfake.New().WithCallFn(func(context.Context, *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
		return nil, errors.New("target b unavailable")
	})
	rem := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
		mu.Lock()
		defer mu.Unlock()
		created = append(created, req.Name)
		return nil
	})
	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Scheduler: func(_ context.Context, wi *backend.WorkflowWorkItem) error {
			proto.Reset(wi.State)
			proto.Merge(wi.State, &protos.WorkflowRuntimeState{
				InstanceId: "wf-1", ContinuedAsNew: true,
				StartEvent: start.GetExecutionStarted(),
				NewEvents: []*protos.HistoryEvent{
					{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}},
					start,
				},
			})
			wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
			return nil
		},
		Actors: fake.New().
			WithReminders(func(context.Context) (actorreminders.Interface, error) { return rem, nil }).
			WithRouter(func(context.Context) (router.Interface, error) { return rt, nil }).
			WithState(func(context.Context) (actorstate.Interface, error) { return store, nil }),
	})
	require.NoError(t, err)
	o := fact.GetOrCreate("wf-1").(*orchestrator)
	o.state = st
	o.rstate = runtimestate.NewWorkflowRuntimeState("wf-1", nil, history)
	o.ometa = o.ometaFromState(o.rstate, start.GetExecutionStarted())

	completed, runErr := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-test"})
	assert.Equal(t, todo.RunCompletedFalse, completed)
	require.ErrorContains(t, runErr, "continue-as-new waits for 1 sent event(s)")
	assert.Zero(t, saves.Load(), "the new generation must not be saved while sends are owed")
	mu.Lock()
	defer mu.Unlock()
	for _, name := range created {
		assert.False(t, strings.HasPrefix(name, reminderPrefixStart), "no start reminder for the new generation: %s", name)
	}
}

// Test_drainOutbox_stopsOnTombstone pins that a delivery already running
// delivers nothing more once the workflow is tombstoned.
func Test_drainOutbox_stopsOnTombstone(t *testing.T) {
	t.Parallel()

	for name, fromReminder := range map[string]bool{"from the reminder": true, "after a save": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls []string
			var o *orchestrator
			o = newDrainOrch(t, []*backend.HistoryEvent{
				sentTo(0, "b", "first", nil),
				sentTo(1, "c", "second", nil),
			}, func(req *internalsv1pb.InternalInvokeRequest) error {
				calls = append(calls, req.GetActor().GetActorId())
				// The workflow is tombstoned while its first target call runs.
				o.ended.Add(1)
				return nil
			})

			err := o.drainOutbox(t.Context(), fromReminder)
			// The reminder run fails so the reminder is not acked; the run
			// after a save leaves that save's reminder in place.
			if fromReminder {
				require.ErrorIs(t, err, errOutboxEnded)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, []string{"b"}, calls)
		})
	}
}

// Test_tombstone_stopsDeliveryBeforeCleanup pins that a running delivery
// sees the tombstone before Tombstone deletes the reminders, which it
// retries after the failure is saved.
func Test_tombstone_stopsDeliveryBeforeCleanup(t *testing.T) {
	t.Parallel()

	o := newDrainOrch(t, []*backend.HistoryEvent{sentTo(0, "b", "first", nil)}, func(*internalsv1pb.InternalInvokeRequest) error {
		return nil
	})
	var seen []uint64
	o.signing = &signing.Signing{
		ActorID:           "wf-1",
		ActorType:         "workflow",
		ActivityActorType: "activity",
		Reminders: remindersfake.New().WithDeleteByActorID(func(context.Context, *actorapi.DeleteRemindersByActorIDRequest) error {
			seen = append(seen, o.ended.Load())
			return nil
		}),
	}
	state, _, err := o.loadInternalState(t.Context())
	require.NoError(t, err)

	_, _, err = o.tombstoneTamperedState(t.Context(), o.stateOptions(), state, errors.New("tampered"))
	require.NoError(t, err)
	assert.Equal(t, []uint64{1, 1}, seen)
}

// Test_purge_stopsDeliveryBeforeCleanup pins that a running delivery sees
// the purge before its rows and reminders are deleted.
func Test_purge_stopsDeliveryBeforeCleanup(t *testing.T) {
	t.Parallel()

	o := newDrainOrch(t, []*backend.HistoryEvent{sentTo(0, "b", "first", nil)}, func(*internalsv1pb.InternalInvokeRequest) error {
		return nil
	})
	var mu sync.Mutex
	var seen []uint64
	o.reminders = remindersfake.New().WithDeleteByActorID(func(context.Context, *actorapi.DeleteRemindersByActorIDRequest) error {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, o.ended.Load())
		return nil
	})
	// A purge runs under the turn lock, which its deactivation waits for.
	unlock, err := o.contextLockMeasured(t.Context(), "purge")
	require.NoError(t, err)
	state, _, err := o.loadInternalState(t.Context())
	require.NoError(t, err)
	require.NoError(t, o.cleanupWorkflowStateInternal(t.Context(), state, true))
	unlock()
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []uint64{1, 1, 1}, seen)
}

// Test_drainOutbox_recordsNothingAfterEnd pins that a delivery whose last
// target call ran across a tombstone or purge does not load and record
// against the state that follows it, which may be a new execution's.
func Test_drainOutbox_recordsNothingAfterEnd(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(*orchestrator){
		"tombstone or purge": func(o *orchestrator) { o.ended.Add(1) },
		// The load after the call finds another execution than the one the
		// cache last held, as after a purge and create on another daprd.
		"replacement the load detects": func(o *orchestrator) {
			o.state = nil
			o.cachedExecutionID = ptr.Of("replaced")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var o *orchestrator
			o = newDrainOrch(t, []*backend.HistoryEvent{sentTo(0, "b", "first", nil)}, func(*internalsv1pb.InternalInvokeRequest) error {
				end(o)
				return nil
			})

			require.ErrorIs(t, o.drainOutbox(t.Context(), true), errOutboxEnded)
			require.NotNil(t, o.state)
			assert.True(t, o.state.HasOutbox(), "the delivery must not record against the state after the workflow ended")
		})
	}
}

// Test_purge_keepsRemindersWhenDeleteFails pins that a purge whose state
// delete fails keeps the reminders, event-notify included, that drive the
// sent events it leaves owed.
func Test_purge_keepsRemindersWhenDeleteFails(t *testing.T) {
	t.Parallel()

	o := newDrainOrch(t, []*backend.HistoryEvent{sentTo(0, "b", "first", nil)}, func(*internalsv1pb.InternalInvokeRequest) error {
		return nil
	})
	var deletes atomic.Int32
	o.reminders = remindersfake.New().WithDeleteByActorID(func(context.Context, *actorapi.DeleteRemindersByActorIDRequest) error {
		deletes.Add(1)
		return nil
	})
	unlock, err := o.contextLockMeasured(t.Context(), "purge")
	require.NoError(t, err)
	defer unlock()
	state, _, err := o.loadInternalState(t.Context())
	require.NoError(t, err)
	o.actorState = statefake.New().WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
		return errors.New("delete failed")
	})

	require.Error(t, o.cleanupWorkflowStateInternal(t.Context(), state, true))
	assert.Zero(t, deletes.Load())
}

// Test_drainOutbox_deliversAfterReplacementInSnapshot pins that a delivery
// whose own snapshot load detects a replaced execution delivers the new
// execution's events in that pass.
func Test_drainOutbox_deliversAfterReplacementInSnapshot(t *testing.T) {
	t.Parallel()

	for name, fromReminder := range map[string]bool{"from the reminder": true, "after a save": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls []string
			o := newDrainOrch(t, []*backend.HistoryEvent{sentTo(0, "b", "first", nil)}, func(req *internalsv1pb.InternalInvokeRequest) error {
				calls = append(calls, req.GetActor().GetActorId())
				return nil
			})
			// The cache last held another execution, as after a purge and
			// create on another daprd.
			o.cachedExecutionID = ptr.Of("replaced")

			require.NoError(t, o.drainOutbox(t.Context(), fromReminder))
			assert.Equal(t, []string{"b"}, calls)
		})
	}
}

// Test_drainOutbox_boundsLockedStoreCalls pins that the store calls the
// delivery makes under the turn lock carry a deadline, even when the delivery
// runs on a context without one: a stalled store must not hold the lock that
// turns and Deactivate wait on.
func Test_drainOutbox_boundsLockedStoreCalls(t *testing.T) {
	t.Parallel()

	o := newDrainOrch(t, []*backend.HistoryEvent{sentTo(0, "b", "first", nil)}, func(*internalsv1pb.InternalInvokeRequest) error {
		return nil
	})
	inner := o.actorState
	var reads, saves, unbounded atomic.Int32
	bounded := func(ctx context.Context) {
		if _, ok := ctx.Deadline(); !ok {
			unbounded.Add(1)
		}
	}
	o.actorState = statefake.New().
		WithGetFn(func(ctx context.Context, req *actorapi.GetStateRequest, lock bool) (*actorapi.StateResponse, error) {
			reads.Add(1)
			bounded(ctx)
			return inner.Get(ctx, req, lock)
		}).
		WithGetBulkFn(func(ctx context.Context, req *actorapi.GetBulkStateRequest, lock bool) (actorapi.BulkStateResponse, error) {
			reads.Add(1)
			bounded(ctx)
			return inner.GetBulk(ctx, req, lock)
		}).
		WithTransactionalStateOperationFn(func(ctx context.Context, ignoreHosted bool, req *actorapi.TransactionalRequest, lock bool) error {
			saves.Add(1)
			bounded(ctx)
			return inner.TransactionalStateOperation(ctx, ignoreHosted, req, lock)
		})

	require.NoError(t, o.drainOutbox(context.Background(), false))
	assert.Positive(t, reads.Load(), "snapshotOutbox loads the state")
	assert.Positive(t, saves.Load(), "drainOutbox saves the emptied outbox")
	assert.Zero(t, unbounded.Load())
}

// Test_holdContinueAsNew_terminatesChildrenOnTimeout pins that a workflow
// terminated because its sends were not delivered in time terminates its
// children too, as the terminate API does by default.
func Test_holdContinueAsNew_terminatesChildrenOnTimeout(t *testing.T) {
	t.Parallel()

	send := sentTo(0, "b", "start", nil)
	send.Timestamp = timestamppb.New(time.Now().Add(-2 * time.Hour))
	o := newDrainOrch(t, []*backend.HistoryEvent{send}, func(*internalsv1pb.InternalInvokeRequest) error {
		return errors.New("target app down")
	})
	unlock, err := o.contextLockMeasured(t.Context(), "test")
	require.NoError(t, err)
	defer unlock()
	state, _, err := o.loadInternalState(t.Context())
	require.NoError(t, err)

	err = o.holdContinueAsNew(t.Context(), state)
	require.Error(t, err)
	assert.True(t, wferrors.IsRecoverable(err))
	require.Len(t, state.Inbox, 1)
	term := state.Inbox[0].GetExecutionTerminated()
	require.NotNil(t, term)
	assert.True(t, term.GetRecurse())
}

// Test_drainOutbox_releasesCompletedState pins that a delivery that empties
// the outbox of a completed workflow drops its cached history, as the turn
// that completes it does when it owes no sends. A running workflow keeps it.
func Test_drainOutbox_releasesCompletedState(t *testing.T) {
	t.Parallel()

	completed := &backend.HistoryEvent{EventId: 1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_ExecutionCompleted{
		ExecutionCompleted: &protos.ExecutionCompletedEvent{WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED},
	}}
	for name, tc := range map[string]struct {
		events   []*backend.HistoryEvent
		released bool
	}{
		"completed": {[]*backend.HistoryEvent{sentTo(0, "b", "done", nil), completed}, true},
		"running":   {[]*backend.HistoryEvent{sentTo(0, "b", "ping", nil)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := newDrainOrch(t, tc.events, func(*internalsv1pb.InternalInvokeRequest) error {
				return nil
			})
			require.NoError(t, o.drainOutbox(t.Context(), false))
			if tc.released {
				assert.Nil(t, o.state)
				assert.Nil(t, o.rstate)
			} else {
				assert.NotNil(t, o.state)
			}
		})
	}
}
