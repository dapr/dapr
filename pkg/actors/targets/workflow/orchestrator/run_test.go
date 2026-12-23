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
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/fake"
	actorreminders "github.com/dapr/dapr/pkg/actors/reminders"
	remindersfake "github.com/dapr/dapr/pkg/actors/reminders/fake"
	actorstate "github.com/dapr/dapr/pkg/actors/state"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/signing"
	"github.com/dapr/dapr/pkg/config"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	staterrors "github.com/dapr/dapr/pkg/runtime/wfengine/state/errors"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
)

// Test_runWorkflow_stateIsolation verifies that a runtime state corrupted by
// the workflow engine is never retained when execution fails. The scenario is
// the ContinueAsNew tight-loop exceeding MaxContinueAsNewCount: the applier
// overwrites *wi.State via *s = *newState, and o.rstate is the same pointer.
// The failure path must invalidate the cached state entirely so the retried
// reminder reloads durable truth from the store instead of running on the
// corrupted rstate (which would make the workflow see wrong input and lose
// events).
func Test_runWorkflow_stateIsolation(t *testing.T) {
	const instanceID = "test-workflow-1"

	startEvent := &protos.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionStarted{
			ExecutionStarted: &protos.ExecutionStartedEvent{
				Name:  "TestWorkflow",
				Input: wrapperspb.String(`0`),
				WorkflowInstance: &protos.WorkflowInstance{
					InstanceId: instanceID,
				},
			},
		},
	}

	history := []*backend.HistoryEvent{
		{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_WorkflowStarted{
				WorkflowStarted: &protos.WorkflowStartedEvent{},
			},
		},
		startEvent,
	}

	inbox := make([]*backend.HistoryEvent, 5)
	for i := range inbox {
		inbox[i] = &protos.HistoryEvent{
			EventId:   int32(i),
			Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_EventRaised{
				EventRaised: &protos.EventRaisedEvent{
					Name: "incr",
				},
			},
		}
	}

	state := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
	})
	for _, e := range inbox {
		state.AddToInbox(e)
	}
	for _, e := range history {
		state.AddToHistory(e)
	}

	rstate := runtimestate.NewWorkflowRuntimeState(instanceID, nil, history)

	originalRstate := proto.Clone(rstate).(*backend.WorkflowRuntimeState)

	schedulerCalled := false
	scheduler := func(_ context.Context, wi *backend.WorkflowWorkItem) error {
		schedulerCalled = true

		// Simulate a non-CAN failure (e.g. gRPC stream disconnect) where
		// the engine mutates wi.State but does NOT set ContinuedAsNew.
		// Without proto.Clone, this mutation would corrupt o.rstate.
		newState := &protos.WorkflowRuntimeState{
			InstanceId:     instanceID,
			ContinuedAsNew: false,
			StartEvent: &protos.ExecutionStartedEvent{
				Name:  "TestWorkflow",
				Input: wrapperspb.String(`999`), // Corrupted input
				WorkflowInstance: &protos.WorkflowInstance{
					InstanceId: instanceID,
				},
			},
			OldEvents: []*protos.HistoryEvent{},
			NewEvents: []*protos.HistoryEvent{},
		}
		// Overwrite wi.State in place, same as the real applier does
		// (*s = *newState) but without copying the protobuf mutex.
		proto.Reset(wi.State)
		proto.Merge(wi.State, newState)

		wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
		return nil
	}

	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		Scheduler:         scheduler,
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors:            fake.New(),
	})
	require.NoError(t, err)

	o := fact.GetOrCreate(instanceID).(*orchestrator)

	o.state = state
	o.rstate = rstate
	o.ometa = o.ometaFromState(rstate, startEvent.GetExecutionStarted())

	reminder := &actorapi.Reminder{Name: "new-event-test"}
	completed, runErr := o.runWorkflow(t.Context(), reminder)

	require.True(t, schedulerCalled, "scheduler should have been called")
	assert.Equal(t, todo.RunCompletedFalse, completed)
	require.Error(t, runErr)

	// CRITICAL ASSERTION: the corrupted rstate must not be retained. The
	// non-CAN abandon path invalidates the whole cached state, so the
	// retried reminder reloads durable truth from the store rather than
	// running on the engine-mutated rstate.
	assert.Nil(t, o.rstate,
		"cached rstate must be invalidated after failed execution, not retained corrupted (StartEvent.Input=%v)",
		o.rstate.GetStartEvent().GetInput().GetValue(),
	)
	assert.Nil(t, o.state, "cached state must be invalidated after failed execution")
	assert.Nil(t, o.ometa, "cached metadata must be invalidated after failed execution")

	// The corruption stayed on the abandoned work item, isolated from the
	// original cached view.
	assert.False(t, proto.Equal(originalRstate, rstate),
		"the engine mutation should have landed on the abandoned work item state")
}

// Test_runWorkflow_canSaveMovesCarryoverToInbox verifies that when CAN
// progress is saved (the engine exceeded MaxContinueAsNewCount), carryover
// EventRaised events are moved from History to Inbox. This prevents duplicate
// event delivery on retry: without the move, the retry would pass all
// original inbox events as NewEvents alongside the carryover OldEvents,
// causing the workflow to see and process duplicate events.
// abandonedCANRun drives runWorkflow with a scheduler that overwrites the
// work item state with canState (a continued-as-new runtime state) and then
// abandons the work item, returning the orchestrator and every reminder
// Create request issued. inbox is the consumed inbox of the abandoned turn.
func abandonedCANRun(t *testing.T, instanceID string, inbox []*backend.HistoryEvent, canState *protos.WorkflowRuntimeState) (*orchestrator, []*actorapi.CreateReminderRequest) {
	t.Helper()

	startEvent := &protos.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionStarted{
			ExecutionStarted: &protos.ExecutionStartedEvent{
				Name:  "TestWorkflow",
				Input: wrapperspb.String(`0`),
				WorkflowInstance: &protos.WorkflowInstance{
					InstanceId: instanceID,
				},
			},
		},
	}
	history := []*backend.HistoryEvent{
		{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_WorkflowStarted{
				WorkflowStarted: &protos.WorkflowStartedEvent{},
			},
		},
		startEvent,
	}

	state := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
	})
	for _, e := range inbox {
		state.AddToInbox(e)
	}
	for _, e := range history {
		state.AddToHistory(e)
	}
	rstate := runtimestate.NewWorkflowRuntimeState(instanceID, nil, history)

	scheduler := func(_ context.Context, wi *backend.WorkflowWorkItem) error {
		proto.Reset(wi.State)
		proto.Merge(wi.State, canState)
		wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
		return nil
	}

	var (
		mu         sync.Mutex
		gotCreates []*actorapi.CreateReminderRequest
	)
	remFake := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
		mu.Lock()
		defer mu.Unlock()
		gotCreates = append(gotCreates, req)
		return nil
	})

	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		Scheduler:         scheduler,
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors: fake.New().WithReminders(func(context.Context) (actorreminders.Interface, error) {
			return remFake, nil
		}),
	})
	require.NoError(t, err)

	o := fact.GetOrCreate(instanceID).(*orchestrator)
	o.state = state
	o.rstate = rstate
	o.ometa = o.ometaFromState(rstate, startEvent.GetExecutionStarted())

	reminder := &actorapi.Reminder{Name: "new-event-test"}
	generation := state.Generation
	completed, runErr := o.runWorkflow(t.Context(), reminder)
	assert.Equal(t, generation+1, o.state.Generation)
	assert.Equal(t, todo.RunCompletedFalse, completed)
	require.Error(t, runErr)

	mu.Lock()
	defer mu.Unlock()
	return o, gotCreates
}

func canRuntimeState(instanceID, input string, extra ...*protos.HistoryEvent) *protos.WorkflowRuntimeState {
	return &protos.WorkflowRuntimeState{
		InstanceId:     instanceID,
		ContinuedAsNew: true,
		StartEvent: &protos.ExecutionStartedEvent{
			Name:  "TestWorkflow",
			Input: wrapperspb.String(input),
			WorkflowInstance: &protos.WorkflowInstance{
				InstanceId: instanceID,
			},
		},
		OldEvents: []*protos.HistoryEvent{},
		NewEvents: append([]*protos.HistoryEvent{
			{
				EventId: -1, Timestamp: timestamppb.Now(),
				EventType: &protos.HistoryEvent_WorkflowStarted{
					WorkflowStarted: &protos.WorkflowStartedEvent{},
				},
			},
			{
				EventId:   -1,
				Timestamp: timestamppb.Now(),
				EventType: &protos.HistoryEvent_ExecutionStarted{
					ExecutionStarted: &protos.ExecutionStartedEvent{
						Name:  "TestWorkflow",
						Input: wrapperspb.String(input),
						WorkflowInstance: &protos.WorkflowInstance{
							InstanceId: instanceID,
						},
					},
				},
			},
		}, extra...),
	}
}

// Test_runWorkflow_canSaveMovesCarryoverToInbox verifies that when the
// engine abandons a work item after continuing-as-new, the newest generation
// is persisted as a pending start: its ExecutionStarted leads the inbox,
// followed by the carryover EventRaised events, history is empty, and a
// start reminder drives the retry. The consumed inbox is discarded.
func Test_runWorkflow_canSaveMovesCarryoverToInbox(t *testing.T) {
	const instanceID = "test-can-carryover"

	inbox := make([]*backend.HistoryEvent, 5)
	for i := range inbox {
		inbox[i] = &protos.HistoryEvent{
			EventId:   int32(i),
			Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_EventRaised{
				EventRaised: &protos.EventRaisedEvent{
					Name: "incr",
				},
			},
		}
	}
	carryover := inbox[3:]

	o, creates := abandonedCANRun(t, instanceID, inbox, canRuntimeState(instanceID, `3`, carryover...))

	require.Len(t, o.state.Inbox, len(carryover)+1)
	assert.Equal(t, `3`, o.state.Inbox[0].GetExecutionStarted().GetInput().GetValue())
	for i, e := range carryover {
		assert.NotNil(t, o.state.Inbox[i+1].GetEventRaised())
		assert.Equal(t, e.GetEventId(), o.state.Inbox[i+1].GetEventId())
	}
	assert.Empty(t, o.state.History)

	require.Len(t, creates, 1)
	assert.True(t, strings.HasPrefix(creates[0].Name, reminderPrefixStart), creates[0].Name)
	assert.Equal(t, instanceID, creates[0].ActorID)
}

// Test_runWorkflow_canAbandonWithoutCarryoverDiscardsConsumedInbox verifies
// that the consumed inbox of an abandoned continued-as-new turn is not
// re-delivered into the new generation even when there is no carryover: the
// previous generation's resolutions would otherwise land ahead of operations
// of the new generation that reuse their event IDs.
func Test_runWorkflow_canAbandonWithoutCarryoverDiscardsConsumedInbox(t *testing.T) {
	const instanceID = "test-can-no-carryover"

	inbox := []*backend.HistoryEvent{
		{
			EventId:   -1,
			Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_TimerFired{
				TimerFired: &protos.TimerFiredEvent{TimerId: 1},
			},
		},
		{
			EventId:   -1,
			Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{
				ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{
					TaskScheduledId: 0,
				},
			},
		},
	}

	o, creates := abandonedCANRun(t, instanceID, inbox, canRuntimeState(instanceID, `1`))

	require.Len(t, o.state.Inbox, 1)
	assert.Equal(t, `1`, o.state.Inbox[0].GetExecutionStarted().GetInput().GetValue())
	assert.Empty(t, o.state.History)
	assert.Empty(t, o.rstate.GetOldEvents())

	names := make([]string, 0, len(creates))
	for _, c := range creates {
		names = append(names, c.Name)
	}
	require.Len(t, creates, 1, "%v", names)
	assert.True(t, strings.HasPrefix(creates[0].Name, reminderPrefixStart), creates[0].Name)
}

// Test_runWorkflow_emptyInboxTerminalCreatesRetentionReminder verifies the
// recovery code path added for orphaned-completed-workflows: when a reminder
// fires on a workflow whose state is already terminal but whose inbox is
// empty (because a previous run drained the inbox and saved completion, but
// the retention reminder Create RPC was lost mid-flight to the scheduler),
// runWorkflow re-issues the retention reminder Create idempotently.
//
// Without this path, a completed workflow whose retention reminder was lost
// would never be purged, even after retention period elapses.
func Test_runWorkflow_emptyInboxTerminalCreatesRetentionReminder(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-empty-inbox-terminal"
	completedAt := time.Now().Add(-1 * time.Hour)

	history := []*backend.HistoryEvent{
		{
			EventId: -1, Timestamp: timestamppb.New(completedAt),
			EventType: &protos.HistoryEvent_WorkflowStarted{
				WorkflowStarted: &protos.WorkflowStartedEvent{},
			},
		},
		{
			EventId: -1, Timestamp: timestamppb.New(completedAt),
			EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{
					Name: "TestWorkflow",
					WorkflowInstance: &protos.WorkflowInstance{
						InstanceId: instanceID,
					},
				},
			},
		},
		{
			EventId: -1, Timestamp: timestamppb.New(completedAt),
			EventType: &protos.HistoryEvent_ExecutionCompleted{
				ExecutionCompleted: &protos.ExecutionCompletedEvent{
					WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED,
				},
			},
		},
	}

	state := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		WorkflowActorType: "dapr.internal.default.testapp.workflow",
		ActivityActorType: "dapr.internal.default.testapp.activity",
	})
	for _, e := range history {
		state.AddToHistory(e)
	}
	// No inbox events: this is the early-exit precondition.

	rstate := runtimestate.NewWorkflowRuntimeState(instanceID, nil, history)
	require.True(t, runtimestate.IsCompleted(rstate),
		"precondition: rstate must be terminal for the early-exit path to fire")

	var (
		mu         sync.Mutex
		gotCreates []*actorapi.CreateReminderRequest
	)
	reminders := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
		mu.Lock()
		defer mu.Unlock()
		gotCreates = append(gotCreates, req)
		return nil
	})

	retentionDur := time.Hour
	o := &orchestrator{
		factory: &factory{
			appID:              "testapp",
			actorType:          "dapr.internal.default.testapp.workflow",
			activityActorType:  "dapr.internal.default.testapp.activity",
			retentionActorType: "dapr.internal.default.testapp.retentioner",
			reminders:          reminders,
			// The empty-inbox path always reloads from the store before
			// acting; serve the same terminal state so the recovery path
			// operates on durable truth.
			actorState:       fakeStoreServingState(t, 0, history, nil),
			actorTypeBuilder: common.NewActorTypeBuilder("default"),
			retentionPolicy: &config.WorkflowStateRetentionPolicy{
				AnyTerminal: &retentionDur,
			},
		},
		actorID: instanceID,
		state:   state,
		rstate:  rstate,
	}

	// Simulate a stale "new-event-..." reminder firing on the now-terminal
	// workflow. The first run that completed this workflow already drained
	// the inbox and saved terminal state, but its retention Create may have
	// been lost (this test exercises only the recovery side of that
	// scenario).
	reminder := &actorapi.Reminder{Name: "new-event-stale"}
	completed, err := o.runWorkflow(t.Context(), reminder)
	require.NoError(t, err)
	assert.Equal(t, todo.RunCompletedTrue, completed,
		"runWorkflow should report success so the firing reminder is consumed")

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, gotCreates, 1,
		"expected exactly one Create call for the recovered retention reminder")

	got := gotCreates[0]
	assert.Equal(t, "dapr.internal.default.testapp.retentioner", got.ActorType,
		"retention reminder must target the retentioner actor type")
	assert.Equal(t, instanceID, got.ActorID)
	assert.Equal(t, "retention", got.Name,
		"retention reminder name must be deterministic (no random suffix) so retries overwrite in place")
}

// Test_runWorkflow_emptyInboxTerminalNoRetentionPolicy verifies the recovery
// path is a no-op when no retention policy is configured: the workflow is
// terminal, inbox is empty, but handleRetention returns nil without creating
// any reminder. The firing reminder must still be consumed (RunCompletedTrue).
func Test_runWorkflow_emptyInboxTerminalNoRetentionPolicy(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-no-retention"

	history := []*backend.HistoryEvent{
		{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_WorkflowStarted{
				WorkflowStarted: &protos.WorkflowStartedEvent{},
			},
		},
		{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_ExecutionCompleted{
				ExecutionCompleted: &protos.ExecutionCompletedEvent{
					WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED,
				},
			},
		},
	}

	state := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		WorkflowActorType: "dapr.internal.default.testapp.workflow",
		ActivityActorType: "dapr.internal.default.testapp.activity",
	})
	for _, e := range history {
		state.AddToHistory(e)
	}

	rstate := runtimestate.NewWorkflowRuntimeState(instanceID, nil, history)

	createCalled := false
	reminders := remindersfake.New().WithCreate(func(_ context.Context, _ *actorapi.CreateReminderRequest) error {
		createCalled = true
		return nil
	})

	o := &orchestrator{
		factory: &factory{
			appID:              "testapp",
			actorType:          "dapr.internal.default.testapp.workflow",
			activityActorType:  "dapr.internal.default.testapp.activity",
			retentionActorType: "dapr.internal.default.testapp.retentioner",
			reminders:          reminders,
			actorState:         fakeStoreServingState(t, 0, history, nil),
			actorTypeBuilder:   common.NewActorTypeBuilder("default"),
			retentionPolicy:    nil,
		},
		actorID: instanceID,
		state:   state,
		rstate:  rstate,
	}

	reminder := &actorapi.Reminder{Name: "new-event-stale"}
	completed, err := o.runWorkflow(t.Context(), reminder)
	require.NoError(t, err)
	assert.Equal(t, todo.RunCompletedTrue, completed)
	assert.False(t, createCalled,
		"no retention reminder should be created when no retention policy is configured")
}

// Test_runWorkflow_emptyInboxNonTerminalSkipsRetention verifies the recovery
// path does not fire on a non-terminal workflow with an empty inbox. The
// existing comment notes this can happen when batch event processing leaves
// stale reminders behind: the runtime must consume the reminder without
// touching the retention reminder.
func Test_runWorkflow_emptyInboxNonTerminalSkipsRetention(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-non-terminal"

	history := []*backend.HistoryEvent{
		{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_WorkflowStarted{
				WorkflowStarted: &protos.WorkflowStartedEvent{},
			},
		},
		{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{
					Name: "TestWorkflow",
					WorkflowInstance: &protos.WorkflowInstance{
						InstanceId: instanceID,
					},
				},
			},
		},
	}

	state := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		WorkflowActorType: "dapr.internal.default.testapp.workflow",
		ActivityActorType: "dapr.internal.default.testapp.activity",
	})
	for _, e := range history {
		state.AddToHistory(e)
	}

	rstate := runtimestate.NewWorkflowRuntimeState(instanceID, nil, history)
	require.False(t, runtimestate.IsCompleted(rstate),
		"precondition: rstate must be non-terminal for this case")

	createCalled := false
	reminders := remindersfake.New().WithCreate(func(_ context.Context, _ *actorapi.CreateReminderRequest) error {
		createCalled = true
		return nil
	})

	// The empty-inbox+non-terminal path drops the in-memory cache and reloads
	// from the store to guard against placement-rebalance staleness. Return an
	// empty payload so the reload reports "no state" and the function returns
	// without touching retention. Verifies the retention guard fires even
	// after the cache-invalidating reload.
	metaETag := "meta-v1"
	metaRow, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{Generation: 1})
	require.NoError(t, err)
	actorState := statefake.New().WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
		// A live instance always has its metadata row; an empty one reads
		// as a concurrent purge.
		if req.Key == wfenginestate.MetadataKey {
			return &actorapi.StateResponse{Data: metaRow, ETag: &metaETag}, nil
		}
		return &actorapi.StateResponse{}, nil
	})

	retentionDur := time.Hour
	o := &orchestrator{
		factory: &factory{
			appID:              "testapp",
			actorType:          "dapr.internal.default.testapp.workflow",
			activityActorType:  "dapr.internal.default.testapp.activity",
			retentionActorType: "dapr.internal.default.testapp.retentioner",
			reminders:          reminders,
			actorState:         actorState,
			actorTypeBuilder:   common.NewActorTypeBuilder("default"),
			retentionPolicy: &config.WorkflowStateRetentionPolicy{
				AnyTerminal: &retentionDur,
			},
		},
		actorID: instanceID,
		state:   state,
		rstate:  rstate,
	}

	reminder := &actorapi.Reminder{Name: "new-event-stale"}
	completed, err := o.runWorkflow(t.Context(), reminder)
	require.NoError(t, err)
	assert.Equal(t, todo.RunCompletedTrue, completed)
	assert.False(t, createCalled,
		"retention reminder must not be created for a non-terminal workflow")
}

// Test_executionStatusForRuntimeStatus verifies the terminal-status to
// metric-label mapping: completed -> success, terminated -> terminated, and
// every other terminal status -> failed. RUNTIME_STATUS_CANCELED is included
// to document that a hypothetical cancelled orchestration would be recorded as
// failed; the engine never actually produces this status for a top-level
// workflow.
func Test_executionStatusForRuntimeStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status api.OrchestrationStatus
		want   string
	}{
		{"completed", api.RUNTIME_STATUS_COMPLETED, diag.StatusSuccess},
		{"terminated", api.RUNTIME_STATUS_TERMINATED, diag.StatusTerminated},
		{"failed", api.RUNTIME_STATUS_FAILED, diag.StatusFailed},
		{"canceled falls back to failed", api.RUNTIME_STATUS_CANCELED, diag.StatusFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, executionStatusForRuntimeStatus(tt.status))
		})
	}
}

func TestFilterValidInboxEvents_EmptyInbox(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	result := filterValidInboxEvents(state)
	assert.Empty(t, result)
}

func TestFilterValidInboxEvents_TaskCompletedValid(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	state.History = []*backend.HistoryEvent{
		{EventId: 1, EventType: &protos.HistoryEvent_TaskScheduled{TaskScheduled: &protos.TaskScheduledEvent{Name: "activity1"}}},
	}
	state.Inbox = []*backend.HistoryEvent{
		{EventId: -1, EventType: &protos.HistoryEvent_TaskCompleted{TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 1, Result: wrapperspb.String("ok")}}},
	}
	result := filterValidInboxEvents(state)
	assert.Len(t, result, 1)
}

func TestFilterValidInboxEvents_TaskCompletedNoMatch(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	state.History = []*backend.HistoryEvent{
		{EventId: 1, EventType: &protos.HistoryEvent_TaskScheduled{TaskScheduled: &protos.TaskScheduledEvent{Name: "activity1"}}},
	}
	state.Inbox = []*backend.HistoryEvent{
		{EventId: -1, EventType: &protos.HistoryEvent_TaskCompleted{TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 999, Result: wrapperspb.String("ok")}}},
	}
	result := filterValidInboxEvents(state)
	assert.Empty(t, result)
}

func TestFilterValidInboxEvents_TaskFailedValid(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	state.History = []*backend.HistoryEvent{
		{EventId: 2, EventType: &protos.HistoryEvent_TaskScheduled{TaskScheduled: &protos.TaskScheduledEvent{Name: "activity2"}}},
	}
	state.Inbox = []*backend.HistoryEvent{
		{EventId: -1, EventType: &protos.HistoryEvent_TaskFailed{TaskFailed: &protos.TaskFailedEvent{TaskScheduledId: 2}}},
	}
	result := filterValidInboxEvents(state)
	assert.Len(t, result, 1)
}

func TestFilterValidInboxEvents_TaskFailedNoMatch(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	state.History = []*backend.HistoryEvent{
		{EventId: 2, EventType: &protos.HistoryEvent_TaskScheduled{TaskScheduled: &protos.TaskScheduledEvent{Name: "activity2"}}},
	}
	state.Inbox = []*backend.HistoryEvent{
		{EventId: -1, EventType: &protos.HistoryEvent_TaskFailed{TaskFailed: &protos.TaskFailedEvent{TaskScheduledId: 777}}},
	}
	result := filterValidInboxEvents(state)
	assert.Empty(t, result)
}

func TestFilterValidInboxEvents_ChildWorkflowCompletedValid(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	state.History = []*backend.HistoryEvent{
		{EventId: 5, EventType: &protos.HistoryEvent_ChildWorkflowInstanceCreated{ChildWorkflowInstanceCreated: &protos.ChildWorkflowInstanceCreatedEvent{}}},
	}
	state.Inbox = []*backend.HistoryEvent{
		{EventId: -1, EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{TaskScheduledId: 5}}},
	}
	result := filterValidInboxEvents(state)
	assert.Len(t, result, 1)
}

func TestFilterValidInboxEvents_ChildWorkflowCompletedNoMatch(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	state.History = []*backend.HistoryEvent{
		{EventId: 5, EventType: &protos.HistoryEvent_ChildWorkflowInstanceCreated{ChildWorkflowInstanceCreated: &protos.ChildWorkflowInstanceCreatedEvent{}}},
	}
	state.Inbox = []*backend.HistoryEvent{
		{EventId: -1, EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{TaskScheduledId: 99}}},
	}
	result := filterValidInboxEvents(state)
	assert.Empty(t, result)
}

func TestFilterValidInboxEvents_ChildWorkflowFailedNoMatch(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	state.History = []*backend.HistoryEvent{
		{EventId: 5, EventType: &protos.HistoryEvent_ChildWorkflowInstanceCreated{ChildWorkflowInstanceCreated: &protos.ChildWorkflowInstanceCreatedEvent{}}},
	}
	state.Inbox = []*backend.HistoryEvent{
		{EventId: -1, EventType: &protos.HistoryEvent_ChildWorkflowInstanceFailed{ChildWorkflowInstanceFailed: &protos.ChildWorkflowInstanceFailedEvent{TaskScheduledId: 42}}},
	}
	result := filterValidInboxEvents(state)
	assert.Empty(t, result)
}

func TestFilterValidInboxEvents_EventRaisedPassesThrough(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	state.Inbox = []*backend.HistoryEvent{
		{EventId: -1, EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "myevent"}}},
	}
	result := filterValidInboxEvents(state)
	assert.Len(t, result, 1)
}

func TestFilterValidInboxEvents_MixedValidAndInvalid(t *testing.T) {
	t.Parallel()
	state := wfenginestate.NewState(wfenginestate.Options{})
	state.History = []*backend.HistoryEvent{
		{EventId: 1, EventType: &protos.HistoryEvent_TaskScheduled{TaskScheduled: &protos.TaskScheduledEvent{Name: "activity1"}}},
		{EventId: 5, EventType: &protos.HistoryEvent_ChildWorkflowInstanceCreated{ChildWorkflowInstanceCreated: &protos.ChildWorkflowInstanceCreatedEvent{}}},
	}
	state.Inbox = []*backend.HistoryEvent{
		{EventId: -1, EventType: &protos.HistoryEvent_TaskCompleted{TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 1, Result: wrapperspb.String("ok")}}},
		{EventId: -1, EventType: &protos.HistoryEvent_TaskCompleted{TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 999, Result: wrapperspb.String("injected")}}},
		{EventId: -1, EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{TaskScheduledId: 5}}},
		{EventId: -1, EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "myevent"}}},
	}
	result := filterValidInboxEvents(state)
	// task 1 valid, task 999 dropped, child 5 valid, event raised kept
	assert.Len(t, result, 3)
}

// Test_runWorkflow_canCarryoverSavesBeforeReminderCreate pins the
// save-before-create ordering of the ContinueAsNew carryover path: creating
// the wake-up reminder before the save lets it fire remotely against un-saved
// state, ack SUCCESS and be deleted, stranding the carryover once the save
// commits.
func Test_runWorkflow_canCarryoverSavesBeforeReminderCreate(t *testing.T) {
	t.Parallel()

	newCanOrchestrator := func(t *testing.T, ops *[]string, lock *sync.Mutex, createErr error) *orchestrator {
		t.Helper()

		const instanceID = "test-can-order"

		startEvent := &protos.HistoryEvent{
			EventId:   -1,
			Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{
					Name:  "TestWorkflow",
					Input: wrapperspb.String(`0`),
					WorkflowInstance: &protos.WorkflowInstance{
						InstanceId: instanceID,
					},
				},
			},
		}

		history := []*backend.HistoryEvent{
			{
				EventId: -1, Timestamp: timestamppb.Now(),
				EventType: &protos.HistoryEvent_WorkflowStarted{
					WorkflowStarted: &protos.WorkflowStartedEvent{},
				},
			},
			startEvent,
		}

		inbox := make([]*backend.HistoryEvent, 3)
		for i := range inbox {
			inbox[i] = &protos.HistoryEvent{
				EventId:   int32(i),
				Timestamp: timestamppb.Now(),
				EventType: &protos.HistoryEvent_EventRaised{
					EventRaised: &protos.EventRaisedEvent{Name: "incr"},
				},
			}
		}

		wfState := wfenginestate.NewState(wfenginestate.Options{
			AppID:             "testapp",
			WorkflowActorType: "workflow",
			ActivityActorType: "activity",
		})
		for _, e := range inbox {
			wfState.AddToInbox(e)
		}
		for _, e := range history {
			wfState.AddToHistory(e)
		}

		canState := &protos.WorkflowRuntimeState{
			InstanceId:     instanceID,
			ContinuedAsNew: true,
			StartEvent: &protos.ExecutionStartedEvent{
				Name:  "TestWorkflow",
				Input: wrapperspb.String(`2`),
				WorkflowInstance: &protos.WorkflowInstance{
					InstanceId: instanceID,
				},
			},
			OldEvents: []*protos.HistoryEvent{},
			NewEvents: append([]*protos.HistoryEvent{
				{
					EventId: -1, Timestamp: timestamppb.Now(),
					EventType: &protos.HistoryEvent_WorkflowStarted{
						WorkflowStarted: &protos.WorkflowStartedEvent{},
					},
				},
			}, inbox[2:]...),
		}

		scheduler := func(_ context.Context, wi *backend.WorkflowWorkItem) error {
			proto.Reset(wi.State)
			proto.Merge(wi.State, canState)
			wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
			return nil
		}

		fakeRems := remindersfake.New().
			WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
				lock.Lock()
				defer lock.Unlock()
				if createErr != nil {
					return createErr
				}
				*ops = append(*ops, "create:"+req.Name)
				return nil
			})

		fakeState := statefake.New().
			WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
				lock.Lock()
				defer lock.Unlock()
				*ops = append(*ops, "save")
				return nil
			})

		fact, err := New(t.Context(), Options{
			AppID:             "testapp",
			WorkflowActorType: "workflow",
			ActivityActorType: "activity",
			Scheduler:         scheduler,
			ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
			Actors: fake.New().
				WithReminders(func(context.Context) (actorreminders.Interface, error) {
					return fakeRems, nil
				}).
				WithState(func(context.Context) (actorstate.Interface, error) {
					return fakeState, nil
				}),
		})
		require.NoError(t, err)

		o := fact.GetOrCreate(instanceID).(*orchestrator)
		o.state = wfState
		o.rstate = runtimestate.NewWorkflowRuntimeState(instanceID, nil, history)
		o.ometa = o.ometaFromState(o.rstate, startEvent.GetExecutionStarted())

		return o
	}

	t.Run("save happens before the carryover reminder create", func(t *testing.T) {
		t.Parallel()

		var (
			lock sync.Mutex
			ops  []string
		)
		o := newCanOrchestrator(t, &ops, &lock, nil)

		completed, runErr := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-test"})
		assert.Equal(t, todo.RunCompletedFalse, completed)
		require.Error(t, runErr)

		lock.Lock()
		defer lock.Unlock()
		require.Len(t, ops, 2)
		assert.Equal(t, "save", ops[0])
		assert.True(t, strings.HasPrefix(ops[1], "create:"+reminderPrefixStart),
			"the pending start reminder must be created after the save, got %q", ops[1])
	})

	// The outbox points into the history ContinueAsNew replaces, so a turn
	// that also stalls must be held, not saved as a stall.
	t.Run("a stalled turn with owed sends is held, not saved", func(t *testing.T) {
		t.Parallel()

		var (
			lock sync.Mutex
			ops  []string
		)
		o := newCanOrchestrator(t, &ops, &lock, nil)
		o.state.ApplyRuntimeStateChanges(&backend.WorkflowRuntimeState{NewEvents: []*backend.HistoryEvent{{
			EventId: 0, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_EventSent{EventSent: &protos.EventSentEvent{InstanceId: "b", Name: "ping"}},
		}}})
		require.True(t, o.state.HasOutbox())
		// No background delivery: the test only checks the turn.
		o.outboxBusy.Store(true)
		run := o.scheduler
		o.scheduler = func(ctx context.Context, wi *backend.WorkflowWorkItem) error {
			err := run(ctx, wi)
			// The helper's turn is abandoned; this one completes.
			callback := wi.Properties[todo.CallbackChannelProperty].(chan bool)
			<-callback
			callback <- true
			wi.State.PendingMessages = append(wi.State.PendingMessages, &protos.WorkflowRuntimeStateMessage{
				HistoryEvent: &protos.HistoryEvent{
					EventId: -1, Timestamp: timestamppb.Now(),
					EventType: &protos.HistoryEvent_ExecutionStalled{ExecutionStalled: &protos.ExecutionStalledEvent{
						Reason: protos.StalledReason_PATCH_MISMATCH,
					}},
				},
			})
			return err
		}

		_, runErr := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-test"})
		require.ErrorContains(t, runErr, "continue-as-new waits")

		lock.Lock()
		defer lock.Unlock()
		assert.NotContains(t, ops, "save")
	})

	t.Run("reminder create failure is recoverable and keeps the cache", func(t *testing.T) {
		t.Parallel()

		var (
			lock sync.Mutex
			ops  []string
		)
		o := newCanOrchestrator(t, &ops, &lock, errors.New("scheduler exploded"))

		completed, runErr := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-test"})
		assert.Equal(t, todo.RunCompletedFalse, completed)
		require.Error(t, runErr)
		assert.True(t, wferrors.IsRecoverable(runErr),
			"a create failure after the save must be recoverable so the driving reminder refires")

		lock.Lock()
		defer lock.Unlock()
		assert.Equal(t, []string{"save"}, ops, "the save must have happened before the failed create")

		require.NotNil(t, o.state, "the cache must not be invalidated: it is consistent with the store post-save")
		assert.Len(t, o.state.Inbox, 2, "the pending start and the carryover must be durable in the inbox")
		assert.NotNil(t, o.state.Inbox[0].GetExecutionStarted())
		assert.NotNil(t, o.state.Inbox[1].GetEventRaised())
	})
}

// fakeStoreServingState returns an actor-state fake whose Get/GetBulk serve
// the given history and inbox as the durable workflow state, in the same key
// layout LoadWorkflowState reads.
func fakeStoreServingState(t *testing.T, generation uint64, history, inbox []*backend.HistoryEvent) *statefake.Fake {
	t.Helper()

	meta := &backend.BackendWorkflowStateMetadata{
		Generation:    generation,
		InboxLength:   uint64(len(inbox)),
		HistoryLength: uint64(len(history)),
	}
	metaData, err := proto.Marshal(meta)
	require.NoError(t, err)

	rows := make(map[string][]byte, len(history)+len(inbox))
	for i, e := range inbox {
		data, merr := proto.Marshal(e)
		require.NoError(t, merr)
		rows[fmt.Sprintf("inbox-%06d", i)] = data
	}
	for i, e := range history {
		data, merr := proto.Marshal(e)
		require.NoError(t, merr)
		rows[fmt.Sprintf("history-%06d", i)] = data
	}

	return statefake.New().
		WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
			if req.Key == wfenginestate.MetadataKey {
				return &actorapi.StateResponse{Data: metaData}, nil
			}
			return &actorapi.StateResponse{}, nil
		}).
		WithGetBulkFn(func(_ context.Context, req *actorapi.GetBulkStateRequest, _ bool) (actorapi.BulkStateResponse, error) {
			res := make(actorapi.BulkStateResponse, len(req.Keys))
			for _, k := range req.Keys {
				res[k] = actorapi.BulkStateEntry{Data: rows[k]}
			}
			return res, nil
		})
}

// terminalHistory returns a minimal completed-workflow history for tests.
func terminalHistory(instanceID string) []*backend.HistoryEvent {
	return []*backend.HistoryEvent{
		{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_WorkflowStarted{
				WorkflowStarted: &protos.WorkflowStartedEvent{},
			},
		},
		{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{
					Name: "TestWorkflow",
					WorkflowInstance: &protos.WorkflowInstance{
						InstanceId: instanceID,
					},
				},
			},
		},
		{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_ExecutionCompleted{
				ExecutionCompleted: &protos.ExecutionCompletedEvent{
					WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED,
				},
			},
		},
	}
}

// Test_runWorkflow_emptyInboxStaleTerminalCacheReloads pins the instance-ID
// reuse hazard on the empty-inbox path: the cached rstate is terminal from
// the PREVIOUS generation while the store already holds the NEW generation's
// pending start (metadata + ExecutionStarted in the inbox, empty history). A
// terminal cache must not be treated as evidence the stored state is
// terminal: acking RunCompletedTrue off it would delete the reminder the new
// generation needs and re-assert retention against the wrong generation. The
// path must reload from the store and drive the pending start instead.
func Test_runWorkflow_emptyInboxStaleTerminalCacheReloads(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-reused-id"

	prevHistory := terminalHistory(instanceID)

	cached := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
	})
	for _, e := range prevHistory {
		cached.AddToHistory(e)
	}

	cachedRstate := runtimestate.NewWorkflowRuntimeState(instanceID, nil, prevHistory)
	require.True(t, runtimestate.IsCompleted(cachedRstate),
		"precondition: the cached rstate must be terminal")

	// The store holds the NEW generation: empty history, pending start in the
	// inbox.
	newGenInbox := []*backend.HistoryEvent{{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionStarted{
			ExecutionStarted: &protos.ExecutionStartedEvent{
				Name:  "TestWorkflow",
				Input: wrapperspb.String(`"gen2"`),
				WorkflowInstance: &protos.WorkflowInstance{
					InstanceId: instanceID,
				},
			},
		},
	}}

	var (
		mu         sync.Mutex
		gotCreates []string
	)
	fakeRems := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
		mu.Lock()
		defer mu.Unlock()
		gotCreates = append(gotCreates, req.Name)
		return nil
	})

	schedulerCalled := false
	scheduler := func(_ context.Context, wi *backend.WorkflowWorkItem) error {
		schedulerCalled = true
		require.Len(t, wi.NewEvents, 1)
		assert.NotNil(t, wi.NewEvents[0].GetExecutionStarted(),
			"the turn must run against the reloaded pending start")
		// Abandon the work item; driving the app is not under test here.
		wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
		return nil
	}

	retentionDur := time.Hour
	fact, err := New(t.Context(), Options{
		AppID:              "testapp",
		WorkflowActorType:  "workflow",
		ActivityActorType:  "activity",
		RetentionActorType: "retentioner",
		Scheduler:          scheduler,
		ActorTypeBuilder:   common.NewActorTypeBuilder("default"),
		RetentionPolicy: &config.WorkflowStateRetentionPolicy{
			AnyTerminal: &retentionDur,
		},
		Actors: fake.New().
			WithReminders(func(context.Context) (actorreminders.Interface, error) {
				return fakeRems, nil
			}).
			WithState(func(context.Context) (actorstate.Interface, error) {
				return fakeStoreServingState(t, 1, nil, newGenInbox), nil
			}),
	})
	require.NoError(t, err)

	o := fact.GetOrCreate(instanceID).(*orchestrator)
	o.state = cached
	o.rstate = cachedRstate
	o.ometa = o.ometaFromState(cachedRstate, nil)

	completed, runErr := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-recreated"})

	assert.True(t, schedulerCalled,
		"the reloaded pending start must be driven, not acked away off the stale terminal cache")
	assert.Equal(t, todo.RunCompletedFalse, completed,
		"the reminder must not be consumed: the new generation still needs it")
	require.Error(t, runErr)

	mu.Lock()
	defer mu.Unlock()
	assert.NotContains(t, gotCreates, "retention",
		"retention must not be re-asserted off the stale terminal cache")
}

// Test_runWorkflow_unstartableStateFailsTerminally verifies that a work item
// against a durable state that can never make progress (inbox events, empty
// history, no pending ExecutionStarted: the committed start was lost) fails
// the instance terminally instead of silently dropping the work: an
// ExecutionCompleted(FAILED) with failure details is committed, the inbox is
// cleared, the retention reminder is created, and the driving reminder is
// consumed so redelivery stops.
// With history signing enabled, the unstartable shape must reach the
// terminal-FAILED classification, not the inbox-tamper tombstone: with no
// signed history there is no attestation to violate, and the tombstone
// appends a completion without a start event, leaving the status PENDING.
func Test_runWorkflow_unstartableStateFailsTerminallyWithSigning(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-unstartable-signed"

	inbox := []*backend.HistoryEvent{{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 2},
		},
	}}

	h := newWakeHarness(t, instanceID, true)
	h.fact.fastPath = true
	h.fact.signer = testAddSigner(t)
	h.orch.signing = &signing.Signing{
		Signer:            h.fact.signer,
		Namespace:         "default",
		ActorID:           instanceID,
		ActorType:         h.fact.actorType,
		ActivityActorType: h.fact.activityActorType,
		Reminders:         h.fact.reminders,
	}
	h.orch.actorState = fakeStoreServingState(t, 0, nil, inbox)
	h.orch.state = nil

	completed, err := h.orch.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-x"})
	require.NoError(t, err)
	assert.Equal(t, todo.RunCompletedTrue, completed)

	require.NotNil(t, h.orch.rstate)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED, runtimestate.RuntimeStatus(h.orch.rstate))
	fd, ferr := runtimestate.FailureDetails(h.orch.rstate)
	require.NoError(t, ferr, "failure details must surface")
	assert.Equal(t, staterrors.ErrorTypeUnstartableState, fd.GetErrorType(),
		"the shape must classify as unstartable, not tampered")
	assert.Empty(t, h.orch.state.Inbox)
}

func Test_runWorkflow_unstartableStateFailsTerminally(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-unstartable"

	inbox := []*backend.HistoryEvent{{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{
				TaskScheduledId: 1,
				Result:          wrapperspb.String(`"orphaned"`),
			},
		},
	}}

	var (
		mu         sync.Mutex
		gotCreates []string
	)
	fakeRems := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
		mu.Lock()
		defer mu.Unlock()
		gotCreates = append(gotCreates, req.Name)
		return nil
	})

	var saves int
	store := fakeStoreServingState(t, 1, nil, inbox).
		WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
			saves++
			return nil
		})

	schedulerCalled := false
	scheduler := func(_ context.Context, wi *backend.WorkflowWorkItem) error {
		schedulerCalled = true
		wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
		return nil
	}

	retentionDur := time.Hour
	fact, err := New(t.Context(), Options{
		AppID:              "testapp",
		WorkflowActorType:  "workflow",
		ActivityActorType:  "activity",
		RetentionActorType: "retentioner",
		Scheduler:          scheduler,
		ActorTypeBuilder:   common.NewActorTypeBuilder("default"),
		RetentionPolicy: &config.WorkflowStateRetentionPolicy{
			AnyTerminal: &retentionDur,
		},
		Actors: fake.New().
			WithReminders(func(context.Context) (actorreminders.Interface, error) {
				return fakeRems, nil
			}).
			WithState(func(context.Context) (actorstate.Interface, error) {
				return store, nil
			}),
	})
	require.NoError(t, err)

	o := fact.GetOrCreate(instanceID).(*orchestrator)

	completed, runErr := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-orphan"})
	require.NoError(t, runErr)
	assert.Equal(t, todo.RunCompletedTrue, completed,
		"the driving reminder must be consumed so redelivery stops")
	assert.False(t, schedulerCalled, "an unstartable state must never reach the engine")
	assert.Equal(t, 1, saves, "the terminal failure must be committed")

	require.NotNil(t, o.state)
	require.Len(t, o.state.History, 2)
	assert.NotNil(t, o.state.History[0].GetExecutionStarted(),
		"a synthetic start must be committed so the FAILED status surfaces (RuntimeStatus reports PENDING without a start event)")
	ec := o.state.History[1].GetExecutionCompleted()
	require.NotNil(t, ec)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED, ec.GetWorkflowStatus())
	require.NotNil(t, ec.GetFailureDetails())
	assert.Equal(t, staterrors.ErrorTypeUnstartableState, ec.GetFailureDetails().GetErrorType())
	assert.Contains(t, ec.GetFailureDetails().GetErrorMessage(), "no pending ExecutionStarted")
	assert.Empty(t, o.state.Inbox, "the undeliverable inbox must be drained with the failure commit")
	assert.Equal(t, api.RUNTIME_STATUS_FAILED, runtimestate.RuntimeStatus(o.rstate))

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, gotCreates, "retention",
		"a terminally failed instance must get its retention reminder")
}

// Test_runWorkflow_pendingStartEmptyHistoryRuns pins the healthy-pending
// shape the unstartable check must never touch: empty history with an
// ExecutionStarted sitting in the inbox awaiting its start reminder. The turn
// must reach the engine exactly as today.
func Test_runWorkflow_pendingStartEmptyHistoryRuns(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-healthy-pending"

	inbox := []*backend.HistoryEvent{{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionStarted{
			ExecutionStarted: &protos.ExecutionStartedEvent{
				Name: "TestWorkflow",
				WorkflowInstance: &protos.WorkflowInstance{
					InstanceId: instanceID,
				},
			},
		},
	}}

	var saves int
	store := fakeStoreServingState(t, 1, nil, inbox).
		WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
			saves++
			return nil
		})

	schedulerCalled := false
	scheduler := func(_ context.Context, wi *backend.WorkflowWorkItem) error {
		schedulerCalled = true
		require.Len(t, wi.NewEvents, 1)
		assert.NotNil(t, wi.NewEvents[0].GetExecutionStarted())
		wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
		return nil
	}

	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		Scheduler:         scheduler,
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors: fake.New().
			WithState(func(context.Context) (actorstate.Interface, error) {
				return store, nil
			}),
	})
	require.NoError(t, err)

	o := fact.GetOrCreate(instanceID).(*orchestrator)

	completed, runErr := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "start"})
	assert.True(t, schedulerCalled, "a healthy pending start must be driven")
	assert.Equal(t, todo.RunCompletedFalse, completed)
	require.Error(t, runErr)
	assert.Zero(t, saves, "nothing may be committed for the abandoned healthy turn")
}

// Test_runWorkflow_unstartableCacheButDurableStartableRetries verifies the
// reclassify-before-acting step: when only the CACHE shows the unstartable
// shape but the durable state holds a pending start, the instance must not be
// failed; the turn is retried against the reloaded state.
func Test_runWorkflow_unstartableCacheButDurableStartableRetries(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-stale-unstartable-cache"

	cached := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
	})
	cached.AddToInbox(&backend.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 1},
		},
	})

	durableInbox := []*backend.HistoryEvent{{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionStarted{
			ExecutionStarted: &protos.ExecutionStartedEvent{
				Name: "TestWorkflow",
				WorkflowInstance: &protos.WorkflowInstance{
					InstanceId: instanceID,
				},
			},
		},
	}}

	var saves int
	store := fakeStoreServingState(t, 1, nil, durableInbox).
		WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
			saves++
			return nil
		})

	schedulerCalled := false
	scheduler := func(_ context.Context, wi *backend.WorkflowWorkItem) error {
		schedulerCalled = true
		wi.Properties[todo.CallbackChannelProperty].(chan bool) <- false
		return nil
	}

	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		Scheduler:         scheduler,
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors: fake.New().
			WithState(func(context.Context) (actorstate.Interface, error) {
				return store, nil
			}),
	})
	require.NoError(t, err)

	o := fact.GetOrCreate(instanceID).(*orchestrator)
	o.state = cached
	o.rstate = runtimestate.NewWorkflowRuntimeState(instanceID, nil, nil)
	o.ometa = o.ometaFromState(o.rstate, nil)

	completed, runErr := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-stale"})
	assert.Equal(t, todo.RunCompletedFalse, completed)
	require.Error(t, runErr)
	assert.True(t, wferrors.IsRecoverable(runErr), "the retry must be recoverable so the reminder refires")
	assert.False(t, schedulerCalled, "the stale-cache turn must be retried, not run")
	assert.Zero(t, saves, "the instance must not be failed off a stale cache")

	require.NotNil(t, o.state, "the cache must hold the reloaded durable state")
	require.Len(t, o.state.Inbox, 1)
	assert.NotNil(t, o.state.Inbox[0].GetExecutionStarted())
}

// Test_runWorkflow_emptyInboxReloadsOnlyAStaleCache verifies that a wake-up
// finding the inbox empty reloads the history only when the cache cannot be
// shown current against the store's metadata row: a fan-out leaves about one
// drained wake-up per activity, and each full reload holds the actor lock.
func Test_runWorkflow_emptyInboxReloadsOnlyAStaleCache(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-drained-wakeup"

	for _, tc := range []struct {
		name            string
		fresh           bool
		noCachedETag    bool
		staleHistory    bool
		storeETag       string
		storeGeneration uint64
		metaErr         bool
		wantBulkGets    int
		wantErr         bool
	}{
		{name: "current cache", storeETag: "meta-v1", storeGeneration: 1, wantBulkGets: 0},
		{name: "stale etag", storeETag: "meta-v2", storeGeneration: 1, wantBulkGets: 1},
		{name: "same etag, other generation", storeETag: "meta-v1", storeGeneration: 2, wantBulkGets: 1},
		{name: "same etag and generation, other history length", staleHistory: true, storeETag: "meta-v1", storeGeneration: 1, wantBulkGets: 1},
		{name: "cache without an etag", noCachedETag: true, storeETag: "meta-v1", storeGeneration: 1, wantBulkGets: 1},
		{name: "fresh load is not reloaded", fresh: true, storeETag: "meta-v1", storeGeneration: 1, wantBulkGets: 1},
		{name: "metadata read fails", storeETag: "meta-v1", storeGeneration: 1, metaErr: true, wantBulkGets: 0, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			history := []*backend.HistoryEvent{
				{
					EventId: -1, Timestamp: timestamppb.Now(),
					EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}},
				},
				{
					EventId: -1, Timestamp: timestamppb.Now(),
					EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
						Name:             "TestWorkflow",
						WorkflowInstance: &protos.WorkflowInstance{InstanceId: instanceID},
					}},
				},
			}

			metaRow, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{
				Generation:    tc.storeGeneration,
				HistoryLength: uint64(len(history)),
			})
			require.NoError(t, err)
			rows := make(map[string][]byte, len(history))
			for i, e := range history {
				data, merr := proto.Marshal(e)
				require.NoError(t, merr)
				rows[fmt.Sprintf("history-%06d", i)] = data
			}

			var bulkGets int
			storeETag := tc.storeETag
			actorState := statefake.New().
				WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
					if req.Key == wfenginestate.MetadataKey {
						if tc.metaErr {
							return nil, errors.New("store unavailable")
						}
						return &actorapi.StateResponse{Data: metaRow, ETag: &storeETag}, nil
					}
					return &actorapi.StateResponse{}, nil
				}).
				WithGetBulkFn(func(_ context.Context, req *actorapi.GetBulkStateRequest, _ bool) (actorapi.BulkStateResponse, error) {
					bulkGets++
					res := make(actorapi.BulkStateResponse, len(req.Keys))
					for _, k := range req.Keys {
						res[k] = actorapi.BulkStateEntry{Data: rows[k]}
					}
					return res, nil
				})

			o := &orchestrator{
				factory: &factory{
					appID:              "testapp",
					actorType:          "dapr.internal.default.testapp.workflow",
					activityActorType:  "dapr.internal.default.testapp.activity",
					retentionActorType: "dapr.internal.default.testapp.retentioner",
					reminders:          remindersfake.New(),
					actorState:         actorState,
					actorTypeBuilder:   common.NewActorTypeBuilder("default"),
				},
				actorID: instanceID,
			}
			if !tc.fresh {
				state := wfenginestate.NewState(wfenginestate.Options{
					AppID:             "testapp",
					WorkflowActorType: "dapr.internal.default.testapp.workflow",
					ActivityActorType: "dapr.internal.default.testapp.activity",
				})
				cachedHistory := history
				if tc.staleHistory {
					cachedHistory = history[:1]
				}
				for _, e := range cachedHistory {
					state.AddToHistory(e)
				}
				if !tc.noCachedETag {
					cachedETag := "meta-v1"
					state.SetMetadataETag(&cachedETag)
				}
				o.state = state
				o.rstate = runtimestate.NewWorkflowRuntimeState(instanceID, nil, history)
			}

			completed, err := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-drained"})
			if tc.wantErr {
				require.Error(t, err)
				assert.Equal(t, todo.RunCompletedFalse, completed, "a failed check must keep the reminder")
			} else {
				require.NoError(t, err)
				assert.Equal(t, todo.RunCompletedTrue, completed)
			}
			assert.Equal(t, tc.wantBulkGets, bulkGets, "history reads")
		})
	}
}

// etagStore serves a workflow's rows like fakeStoreServingState, with an ETag
// on the metadata row, and counts the history reloads.
func etagStore(t *testing.T, etag string, generation uint64, history, inbox []*backend.HistoryEvent, bulkGets *atomic.Int32) *statefake.Fake {
	t.Helper()

	meta, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{
		Generation:    generation,
		InboxLength:   uint64(len(inbox)),
		HistoryLength: uint64(len(history)),
	})
	require.NoError(t, err)
	rows := make(map[string][]byte, len(history)+len(inbox))
	for i, e := range inbox {
		data, merr := proto.Marshal(e)
		require.NoError(t, merr)
		rows[fmt.Sprintf("inbox-%06d", i)] = data
	}
	for i, e := range history {
		data, merr := proto.Marshal(e)
		require.NoError(t, merr)
		rows[fmt.Sprintf("history-%06d", i)] = data
	}

	// The metadata and parent-notify rows are served by Get in a bulk read
	// too, so a test overriding Get controls them on both paths. A bulk read
	// counts as a history read unless it reads only those rows and the first
	// history row, as the settled check does.
	f := statefake.New()
	return f.
		WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
			if req.Key == wfenginestate.MetadataKey {
				return &actorapi.StateResponse{Data: meta, ETag: &etag}, nil
			}
			return &actorapi.StateResponse{}, nil
		}).
		WithGetBulkFn(func(ctx context.Context, req *actorapi.GetBulkStateRequest, lock bool) (actorapi.BulkStateResponse, error) {
			res := make(actorapi.BulkStateResponse, len(req.Keys))
			history := false
			for _, k := range req.Keys {
				if k != wfenginestate.MetadataKey && k != wfenginestate.ParentNotifyKey {
					history = history || k != wfenginestate.HistoryKey(0)
					res[k] = actorapi.BulkStateEntry{Data: rows[k]}
					continue
				}
				r, err := f.Get(ctx, &actorapi.GetStateRequest{ActorType: req.ActorType, ActorID: req.ActorID, Key: k}, lock)
				if err != nil {
					return nil, err
				}
				res[k] = actorapi.BulkStateEntry{Data: r.Data, ETag: r.ETag}
			}
			if history {
				bulkGets.Add(1)
			}
			return res, nil
		})
}

// cachedWithETag returns a cached state holding history, as last saved under
// etag.
func cachedWithETag(history []*backend.HistoryEvent, etag string) *wfenginestate.State {
	state := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
	})
	for _, e := range history {
		state.AddToHistory(e)
	}
	state.SetMetadataETag(&etag)
	return state
}

// Test_runWorkflow_emptyInboxDrivesAPendingDurableEvent verifies that a cache
// whose ETag, generation and history length match the store's metadata row
// is still reloaded when the row records a pending inbox event, which the
// turn then processes instead of acking the wake-up away.
func Test_runWorkflow_emptyInboxDrivesAPendingDurableEvent(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-pending-durable-event"
	history := terminalHistory(instanceID)[:2]
	inbox := []*backend.HistoryEvent{{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "go"}},
	}}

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
			return etagStore(t, "meta-v1", 1, history, inbox, &bulkGets), nil
		}),
	})
	require.NoError(t, err)

	o := fact.GetOrCreate(instanceID).(*orchestrator)
	o.state = cachedWithETag(history, "meta-v1")
	o.primeCachedState(o.state, nil)

	completed, err := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-pending"})
	require.Error(t, err, "the abandoned turn keeps the reminder")
	assert.Equal(t, todo.RunCompletedFalse, completed)
	assert.Equal(t, int32(1), bulkGets.Load(), "the cache must be reloaded")
	require.Len(t, driven, 1, "the durable event must be driven, not acked away")
	assert.Equal(t, "go", driven[0].GetEventRaised().GetName())
}

// Test_runWorkflow_emptyInboxReloadsATerminalCache verifies that an
// empty-inbox wake-up of a completed instance reads the stored state even when
// the store's metadata row matches what the actor holds, a terminal cache or a
// settled record. Settling a terminal instance reads what the row does not
// cover: here the instance was purged and recreated, so its generation
// restarted at 1, and it completed again with as many events under an ETag
// the store reused. Retention must be armed from the stored completion, not
// the held one, which would purge the new execution early or not at all.
func Test_runWorkflow_emptyInboxReloadsATerminalCache(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-recreated-after-purge"
	cachedHistory := terminalHistory(instanceID)
	storedHistory := terminalHistory(instanceID)
	cachedAt := time.Now().Add(-time.Hour).UTC()
	storedAt := time.Now().UTC()
	cachedHistory[0].Timestamp = timestamppb.New(cachedAt.Add(-time.Minute))
	storedHistory[0].Timestamp = timestamppb.New(storedAt.Add(-time.Minute))
	cachedHistory[2].Timestamp = timestamppb.New(cachedAt)
	storedHistory[2].Timestamp = timestamppb.New(storedAt)
	cachedFirstRow, err := proto.Marshal(cachedHistory[0])
	require.NoError(t, err)

	for name, hold := range map[string]func(o *orchestrator){
		"terminal cache": func(o *orchestrator) {
			o.state = cachedWithETag(cachedHistory, "meta-v1")
			o.primeCachedState(o.state, nil)
			require.True(t, runtimestate.IsCompleted(o.rstate), "precondition: the cache is terminal")
		},
		"settled record": func(o *orchestrator) {
			o.settled = &settledTerminal{etag: "meta-v1", generation: 1, historyLength: uint64(len(cachedHistory)), firstRow: cachedFirstRow}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				bulkGets atomic.Int32
				mu       sync.Mutex
				dues     = map[string]string{}
			)
			retention := time.Hour
			fact, err := New(t.Context(), Options{
				AppID:              "testapp",
				WorkflowActorType:  "workflow",
				ActivityActorType:  "activity",
				RetentionActorType: "retentioner",
				ActorTypeBuilder:   common.NewActorTypeBuilder("default"),
				RetentionPolicy:    &config.WorkflowStateRetentionPolicy{AnyTerminal: &retention},
				Actors: fake.New().
					WithReminders(func(context.Context) (actorreminders.Interface, error) {
						return remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
							mu.Lock()
							defer mu.Unlock()
							dues[req.Name] = req.DueTime
							return nil
						}), nil
					}).
					WithState(func(context.Context) (actorstate.Interface, error) {
						return etagStore(t, "meta-v1", 1, storedHistory, nil, &bulkGets), nil
					}),
			})
			require.NoError(t, err)

			o := fact.GetOrCreate(instanceID).(*orchestrator)
			hold(o)

			completed, err := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-late"})
			require.NoError(t, err)
			assert.Equal(t, todo.RunCompletedTrue, completed)
			assert.Equal(t, int32(1), bulkGets.Load(), "the stored state must be read")

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, storedAt.Add(retention).Format(time.RFC3339Nano), dues[retentionReminderName],
				"retention must run from the stored completion")
		})
	}
}

// Test_confirmCachedState_checksMoreThanTheETag verifies that a drop is
// acked off the cache only when the store's metadata row describes it: the
// post-save refresh can record a peer's ETag, and a store can restart a
// row's version when it is recreated, so a matching ETag alone does not show
// the cache current.
func Test_confirmCachedState_checksMoreThanTheETag(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-confirm"
	history := terminalHistory(instanceID)[:2]

	for _, tc := range []struct {
		name       string
		etag       string
		generation uint64
		history    []*backend.HistoryEvent
		wantStale  bool
	}{
		{name: "current", etag: "meta-v1", generation: 1, history: history},
		{name: "other etag", etag: "meta-v2", generation: 1, history: history, wantStale: true},
		{name: "same etag, other generation", etag: "meta-v1", generation: 2, history: history, wantStale: true},
		{name: "same etag, other history length", etag: "meta-v1", generation: 1, history: terminalHistory(instanceID), wantStale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var bulkGets atomic.Int32
			o := &orchestrator{
				factory: &factory{
					actorType:  "workflow",
					actorState: etagStore(t, tc.etag, tc.generation, tc.history, nil, &bulkGets),
				},
				actorID: instanceID,
			}
			state := cachedWithETag(history, "meta-v1")
			o.state = state

			err := o.confirmCachedState(t.Context(), state)
			if !tc.wantStale {
				require.NoError(t, err)
				assert.NotNil(t, o.state, "a current cache is kept")
				return
			}
			require.Error(t, err)
			assert.True(t, wferrors.IsRecoverable(err), "the sender retries against a fresh load")
			assert.Nil(t, o.state, "a stale cache is dropped")
		})
	}
}

// Test_runWorkflowFromReminder_settledTerminalSkipsTheFullLoad verifies that a
// fan-out's leftover wake-ups of a completed instance ack after one metadata
// read once the instance was loaded whole and settled with nothing owed, and
// that any write to the instance brings the full load back.
func Test_runWorkflowFromReminder_settledTerminalSkipsTheFullLoad(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-settled"
	history := terminalHistory(instanceID)
	meta, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{Generation: 1, HistoryLength: uint64(len(history))})
	require.NoError(t, err)

	var (
		bulkGets atomic.Int32
		turns    atomic.Int32
		etag     atomic.Pointer[string]
	)
	v1 := "meta-v1"
	etag.Store(&v1)
	store := etagStore(t, v1, 1, history, nil, &bulkGets).
		WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
			if req.Key == wfenginestate.MetadataKey {
				return &actorapi.StateResponse{Data: meta, ETag: etag.Load()}, nil
			}
			return &actorapi.StateResponse{}, nil
		})
	fact, err := New(t.Context(), Options{
		AppID:              "testapp",
		WorkflowActorType:  "workflow",
		ActivityActorType:  "activity",
		RetentionActorType: "retentioner",
		ActorTypeBuilder:   common.NewActorTypeBuilder("default"),
		Scheduler: func(context.Context, *backend.WorkflowWorkItem) error {
			turns.Add(1)
			return errors.New("no engine in this test")
		},
		Actors: fake.New().
			WithReminders(func(context.Context) (actorreminders.Interface, error) {
				return remindersfake.New(), nil
			}).
			WithState(func(context.Context) (actorstate.Interface, error) {
				return store, nil
			}),
	})
	require.NoError(t, err)
	o := fact.GetOrCreate(instanceID).(*orchestrator)
	// The rest of the fan-out's wake-ups wait on the lock behind each one.
	o.lockWaiters.Store(1)

	wake := func(name string) {
		t.Helper()
		require.NoError(t, o.runWorkflowFromReminder(t.Context(), &actorapi.Reminder{Name: name}))
		assert.False(t, o.closed.Load(), "a settled terminal instance must stay resident while wake-ups wait")
		assert.Nil(t, o.state, "the settled instance must not keep its history")
	}

	wake("new-event-tc-1")
	require.Equal(t, int32(1), bulkGets.Load(), "the first wake-up loads the instance whole")
	wake("new-event-tc-2")
	wake("new-event-tc-3")
	assert.Equal(t, int32(1), bulkGets.Load(), "later wake-ups must not reload the history")

	v2 := "meta-v2"
	etag.Store(&v2)
	wake("new-event-tc-4")
	assert.Equal(t, int32(2), bulkGets.Load(), "a write to the instance must bring the full load back")
	wake("new-event-tc-5")
	assert.Equal(t, int32(2), bulkGets.Load(), "the reload settles the instance again")

	o.foldPending = []*foldEntry{{
		event: &backend.HistoryEvent{EventId: -1, EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 0},
		}},
		gen:       1,
		committed: make(chan struct{}),
	}}
	require.Error(t, o.runWorkflowFromReminder(t.Context(), &actorapi.Reminder{Name: "new-event-tc-6"}))
	assert.Equal(t, int32(1), turns.Load(), "a held completion must reach a turn, not an ack off the record")
	assert.Equal(t, int32(3), bulkGets.Load())
	assert.Nil(t, o.settled)

	o.settled = &settledTerminal{etag: v2, generation: 1, historyLength: uint64(len(history))}
	_, _, err = o.executeMethod(t.Context(), "unknown", nil, nil, nil, nil)
	require.Error(t, err)
	assert.Nil(t, o.settled, "a method call must drop the settled record")

	o.lockWaiters.Store(0)
	require.NoError(t, o.runWorkflowFromReminder(t.Context(), &actorapi.Reminder{Name: "new-event-tc-7"}))
	assert.True(t, o.closed.Load(), "an ack no call waits behind must deactivate the instance")
}

// Test_settledUnchanged_needsTheWholeRowAndNoOwedNotification covers the two
// ways a store can show a settled record a different instance: a peer write
// (a new ETag, as every save rewrites the metadata row), and a purge then
// recreate on a store that restarts a row's version, whose row can repeat the
// ETag but not, while it owes its parent the completion, the empty
// parent-notify row.
func Test_settledUnchanged_needsTheWholeRowAndNoOwedNotification(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-settled-check"
	history := terminalHistory(instanceID)
	firstRow, err := proto.Marshal(history[0])
	require.NoError(t, err)
	settled := &settledTerminal{etag: "meta-v1", generation: 1, historyLength: uint64(len(history)), firstRow: firstRow}
	recreated := slices.Clone(history)
	recreated[0] = proto.Clone(history[0]).(*backend.HistoryEvent)
	recreated[0].Timestamp = timestamppb.New(history[0].GetTimestamp().AsTime().Add(time.Hour))

	for _, tc := range []struct {
		name         string
		etag         string
		generation   uint64
		history      []*backend.HistoryEvent
		inbox        []*backend.HistoryEvent
		parentNotify bool
		want         bool
	}{
		{name: "unchanged", etag: "meta-v1", generation: 1, history: history, want: true},
		{name: "written since", etag: "meta-v2", generation: 1, history: history},
		{name: "same etag, other generation", etag: "meta-v1", generation: 2, history: history},
		{name: "same etag, other history length", etag: "meta-v1", generation: 1, history: history[:2]},
		{name: "pending inbox event", etag: "meta-v1", generation: 1, history: history, inbox: history[:1]},
		{name: "notification owed to a parent", etag: "meta-v1", generation: 1, history: history, parentNotify: true},
		{name: "recreated with the same row", etag: "meta-v1", generation: 1, history: recreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var bulkGets atomic.Int32
			meta, err := proto.Marshal(&backend.BackendWorkflowStateMetadata{
				Generation: tc.generation, InboxLength: uint64(len(tc.inbox)), HistoryLength: uint64(len(tc.history)),
			})
			require.NoError(t, err)
			store := etagStore(t, tc.etag, tc.generation, tc.history, tc.inbox, &bulkGets).
				WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
					switch {
					case req.Key == wfenginestate.MetadataKey:
						return &actorapi.StateResponse{Data: meta, ETag: &tc.etag}, nil
					case req.Key == wfenginestate.ParentNotifyKey && tc.parentNotify:
						return &actorapi.StateResponse{Data: []byte{1}}, nil
					}
					return &actorapi.StateResponse{}, nil
				})
			o := &orchestrator{
				factory: &factory{actorType: "workflow", actorState: store},
				actorID: instanceID,
				settled: settled,
			}

			got, err := o.settledUnchanged(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Zero(t, bulkGets.Load(), "the check must not read the history")
		})
	}
}

func Test_handleRetention_perWorkflowPrecedence(t *testing.T) {
	t.Parallel()

	const (
		order = "order"
		audit = "audit"
		legal = "legal"
		other = "other"
	)
	d := func(v time.Duration) *time.Duration { return &v }
	appWide := &config.WorkflowStateRetentionPolicy{
		Completed:   d(time.Minute),
		Failed:      d(2 * time.Minute),
		AnyTerminal: d(time.Hour),
		Workflows: []config.NamedWorkflowStateRetentionPolicy{
			{Name: order, Completed: d(0), AnyTerminal: d(10 * time.Minute)},
			{Name: audit, Failed: d(5 * time.Minute)},
			{Name: legal, RetainForever: true},
		},
	}
	namesOnly := &config.WorkflowStateRetentionPolicy{
		Workflows: []config.NamedWorkflowStateRetentionPolicy{{Name: order, Completed: d(time.Second)}},
	}

	const (
		completed  = protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED
		failed     = protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED
		terminated = protos.OrchestrationStatus_ORCHESTRATION_STATUS_TERMINATED
	)

	tests := map[string]struct {
		policy *config.WorkflowStateRetentionPolicy
		name   string
		status protos.OrchestrationStatus
		want   *time.Duration
		reused bool
	}{
		"per-name specific wins":                       {appWide, order, completed, d(0), false},
		"per-name anyTerminal beats app-wide specific": {appWide, order, failed, d(10 * time.Minute), false},
		"unset per-name falls to app-wide specific":    {appWide, audit, completed, d(time.Minute), false},
		"unset per-name falls to app-wide anyTerminal": {appWide, audit, terminated, d(time.Hour), false},
		"unknown name uses app-wide":                   {appWide, other, completed, d(time.Minute), false},
		"nothing configured for the status":            {namesOnly, order, failed, nil, false},
		"nothing configured, reused ID":                {namesOnly, order, failed, nil, true},
		"retainForever entry ignores app-wide":         {appWide, legal, completed, nil, false},
		"retainForever entry, reused ID":               {appWide, legal, failed, nil, true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var creates []*actorapi.CreateReminderRequest
			var deletes []*actorapi.DeleteReminderRequest
			o := &orchestrator{
				factory: &factory{
					retentionActorType: "dapr.internal.default.testapp.retentioner",
					reminders: remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
						creates = append(creates, req)
						return nil
					}).WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
						deletes = append(deletes, req)
						return nil
					}),
					retentionPolicy: tc.policy,
				},
				actorID: "wf-1",
			}

			completedAt := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
			state := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"})
			if tc.reused {
				state.Generation = 2
			}
			state.AddToHistory(&backend.HistoryEvent{EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{Name: tc.name},
			}})
			require.NoError(t, o.handleRetention(t.Context(), state, tc.status, completedAt))

			if tc.want == nil {
				assert.Empty(t, creates)
				if !tc.reused {
					assert.Empty(t, deletes, "a fresh instance cannot hold a previous run's reminder")
					return
				}
				require.Len(t, deletes, 1)
				assert.Equal(t, "retention", deletes[0].Name)
				return
			}
			require.Len(t, creates, 1)
			assert.Equal(t, "retention", creates[0].Name)
			assert.Empty(t, deletes)
			assert.Equal(t, completedAt.Add(*tc.want).Format(time.RFC3339Nano), creates[0].DueTime)
		})
	}
}

// Test_handleRetention_staleRun covers what keeps a previous run's retention
// reminder from purging a later run of the same instance ID.
func Test_handleRetention_staleRun(t *testing.T) {
	t.Parallel()

	const actorID = "wf-stale"
	stateOf := func(executionID string, generation uint64) *wfenginestate.State {
		state := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"})
		state.Generation = generation
		es := &protos.ExecutionStartedEvent{Name: "wf", WorkflowInstance: &protos.WorkflowInstance{InstanceId: actorID}}
		if executionID != "" {
			es.WorkflowInstance.ExecutionId = wrapperspb.String(executionID)
		}
		state.AddToHistory(&backend.HistoryEvent{EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: es}})
		return state
	}
	const completed = protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED

	t.Run("a failed delete fails the settle, a missing reminder does not", func(t *testing.T) {
		t.Parallel()
		for name, tc := range map[string]struct {
			err     error
			wantErr bool
		}{
			"unavailable": {grpcstatus.Error(codes.Unavailable, "down"), true},
			"not found":   {grpcstatus.Error(codes.NotFound, "gone"), false},
			"deleted":     {nil, false},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				o := &orchestrator{
					factory: &factory{
						reminders: remindersfake.New().WithDelete(func(context.Context, *actorapi.DeleteReminderRequest) error {
							return tc.err
						}),
						retentionPolicy: &config.WorkflowStateRetentionPolicy{},
					},
					actorID: actorID,
				}
				err := o.handleRetention(t.Context(), stateOf("run-2", 2), completed, time.Now())
				assert.Equal(t, tc.wantErr, err != nil, "%v", err)
			})
		}
	})

	t.Run("the reminder carries the run's execution ID", func(t *testing.T) {
		t.Parallel()
		var creates []*actorapi.CreateReminderRequest
		ttl := time.Minute
		o := &orchestrator{
			factory: &factory{
				reminders: remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
					creates = append(creates, req)
					return nil
				}),
				retentionPolicy: &config.WorkflowStateRetentionPolicy{AnyTerminal: &ttl},
			},
			actorID: actorID,
		}
		require.NoError(t, o.handleRetention(t.Context(), stateOf("run-1", 1), completed, time.Now()))
		require.Len(t, creates, 1)
		var got wrapperspb.StringValue
		require.NoError(t, creates[0].Data.UnmarshalTo(&got))
		assert.Equal(t, "run-1", got.GetValue())
	})

	t.Run("a purge for another run is stale", func(t *testing.T) {
		t.Parallel()
		o := &orchestrator{factory: &factory{}, actorID: actorID}
		meta := func(id string) map[string]*internalsv1pb.ListStringValue {
			return map[string]*internalsv1pb.ListStringValue{
				todo.MetadataPurgeRetentionExecutionID: {Values: []string{id}},
			}
		}
		assert.True(t, o.retentionPurgeIsStale(meta("run-1"), stateOf("run-2", 2)))
		assert.False(t, o.retentionPurgeIsStale(meta("run-2"), stateOf("run-2", 2)))
		assert.False(t, o.retentionPurgeIsStale(nil, stateOf("run-2", 2)), "a reminder from an older host carries no ID")
		assert.False(t, o.retentionPurgeIsStale(meta("run-1"), stateOf("", 1)), "a run without an ID cannot be judged")
	})
}

// A turn that sends an event saves it in the outbox and starts its delivery
// at once, without waiting for the event-notify reminder.
func Test_runWorkflow_savedSendStartsDelivery(t *testing.T) {
	const instanceID = "test-send-kick"

	startEvent := &protos.HistoryEvent{
		EventId: -1, Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
			Name:             "TestWorkflow",
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: instanceID},
		}},
	}
	history := []*backend.HistoryEvent{
		{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}},
		startEvent,
	}
	raised := &protos.HistoryEvent{
		EventId: -1, Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "go"}},
	}

	wfState := wfenginestate.NewState(wfenginestate.Options{AppID: "testapp", WorkflowActorType: "workflow", ActivityActorType: "activity"})
	wfState.AddToInbox(raised)
	for _, e := range history {
		wfState.AddToHistory(e)
	}

	scheduler := func(_ context.Context, wi *backend.WorkflowWorkItem) error {
		proto.Reset(wi.State)
		proto.Merge(wi.State, &protos.WorkflowRuntimeState{
			InstanceId: instanceID,
			StartEvent: startEvent.GetExecutionStarted(),
			OldEvents:  history,
			NewEvents: []*protos.HistoryEvent{
				{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}}},
				raised,
				{EventId: 0, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_EventSent{EventSent: &protos.EventSentEvent{InstanceId: "b", Name: "ping"}}},
			},
		})
		wi.Properties[todo.CallbackChannelProperty].(chan bool) <- true
		return nil
	}

	var saves atomic.Int32
	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		WorkflowActorType: "workflow",
		ActivityActorType: "activity",
		Scheduler:         scheduler,
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors: fake.New().
			WithReminders(func(context.Context) (actorreminders.Interface, error) {
				return remindersfake.New(), nil
			}).
			WithState(func(context.Context) (actorstate.Interface, error) {
				return statefake.New().WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
					saves.Add(1)
					return nil
				}), nil
			}),
	})
	require.NoError(t, err)

	o := fact.GetOrCreate(instanceID).(*orchestrator)
	o.state = wfState
	o.rstate = runtimestate.NewWorkflowRuntimeState(instanceID, nil, history)
	o.ometa = o.ometaFromState(o.rstate, startEvent.GetExecutionStarted())
	// No background delivery: the test only checks that the turn asks for one.
	o.outboxBusy.Store(true)

	_, err = o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-test"})
	require.NoError(t, err)

	assert.Positive(t, saves.Load())
	assert.True(t, o.state.HasOutbox(), "the sent event is saved in the outbox")
	assert.True(t, o.outboxKicked.Load(), "the save starts a delivery")
}
