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
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	remindersfake "github.com/dapr/dapr/pkg/actors/reminders/fake"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/signing"
	"github.com/dapr/dapr/pkg/config"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
)

const (
	retentionTestAppID           = "testapp"
	retentionTestWorkflowType    = "dapr.internal.default.testapp.workflow"
	retentionTestActivityType    = "dapr.internal.default.testapp.activity"
	retentionTestRetentionerType = "dapr.internal.default.testapp.retentioner"
)

// retentionStore is an in-memory workflow actor state store: saves apply
// their operations, loads read what was saved.
type retentionStore struct {
	lock sync.Mutex
	rows map[string][]byte
	n    int
}

func (s *retentionStore) fake() *statefake.Fake {
	s.rows = map[string][]byte{}
	return statefake.New().
		WithTransactionalStateOperationFn(func(_ context.Context, _ bool, req *actorapi.TransactionalRequest, _ bool) error {
			s.lock.Lock()
			defer s.lock.Unlock()
			for _, op := range req.Operations {
				switch r := op.Request.(type) {
				case actorapi.TransactionalUpsert:
					b, _ := r.Value.([]byte)
					s.rows[r.Key] = b
				case actorapi.TransactionalDelete:
					delete(s.rows, r.Key)
				}
			}
			s.n++
			return nil
		}).
		WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
			s.lock.Lock()
			defer s.lock.Unlock()
			data, ok := s.rows[req.Key]
			if !ok {
				return &actorapi.StateResponse{}, nil
			}
			etag := strconv.Itoa(s.n)
			return &actorapi.StateResponse{Data: data, ETag: &etag}, nil
		}).
		WithGetBulkFn(func(_ context.Context, req *actorapi.GetBulkStateRequest, _ bool) (actorapi.BulkStateResponse, error) {
			s.lock.Lock()
			defer s.lock.Unlock()
			etag := strconv.Itoa(s.n)
			res := make(actorapi.BulkStateResponse, len(req.Keys))
			for _, k := range req.Keys {
				if data, ok := s.rows[k]; ok {
					res[k] = actorapi.BulkStateEntry{Data: data, ETag: &etag}
				} else {
					res[k] = actorapi.BulkStateEntry{}
				}
			}
			return res, nil
		})
}

func (s *retentionStore) has(key string) bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	_, ok := s.rows[key]
	return ok
}

// Test_retention_decidedAtCompletion: the save that commits a run's
// completion records its retention decision, and a settle after the policy
// was reloaded re-creates the reminder from that decision.
func Test_retention_decidedAtCompletion(t *testing.T) {
	t.Parallel()

	const (
		actorID      = "wf-stable"
		workflowName = "order"
	)
	d := func(v time.Duration) *time.Duration { return &v }
	completedAt := time.Date(2026, 12, 15, 10, 0, 0, 123456789, time.UTC)
	completed := protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED

	keepOrder := []config.NamedWorkflowStateRetentionPolicy{{Name: workflowName, RetainForever: true}}

	tests := map[string]struct {
		before, after *config.WorkflowStateRetentionPolicy
		generation    uint64
		// row is whether the completing save writes the retention row.
		row bool
		// want is the deadline the settle after the reload creates the
		// reminder at, nil when it creates none.
		want *time.Time
		// wantDelete is whether the settle deletes a previous run's reminder.
		wantDelete bool
	}{
		"a shortened TTL does not move the deadline": {
			before: &config.WorkflowStateRetentionPolicy{AnyTerminal: d(time.Hour)},
			after:  &config.WorkflowStateRetentionPolicy{AnyTerminal: d(time.Second)},
			row:    true,
			want:   new(completedAt.Add(time.Hour)),
		},
		"a per-name TTL added after completion does not move the deadline": {
			before: &config.WorkflowStateRetentionPolicy{Completed: d(time.Hour)},
			after: &config.WorkflowStateRetentionPolicy{Completed: d(time.Hour), Workflows: []config.NamedWorkflowStateRetentionPolicy{
				{Name: workflowName, Completed: d(time.Second)},
			}},
			row:  true,
			want: new(completedAt.Add(time.Hour)),
		},
		"retainForever set after completion does not drop the deadline": {
			before: &config.WorkflowStateRetentionPolicy{Completed: d(time.Hour)},
			after:  &config.WorkflowStateRetentionPolicy{Completed: d(time.Hour), Workflows: keepOrder},
			row:    true,
			want:   new(completedAt.Add(time.Hour)),
		},
		"removing the policy does not drop the deadline": {
			before: &config.WorkflowStateRetentionPolicy{AnyTerminal: d(time.Hour)},
			after:  nil,
			row:    true,
			want:   new(completedAt.Add(time.Hour)),
		},
		"a run kept by retainForever stays kept": {
			before: &config.WorkflowStateRetentionPolicy{AnyTerminal: d(time.Hour), Workflows: keepOrder},
			after:  &config.WorkflowStateRetentionPolicy{AnyTerminal: d(time.Second)},
			row:    true,
		},
		"a run with no TTL for its status stays kept when one is added": {
			before: &config.WorkflowStateRetentionPolicy{Failed: d(time.Hour)},
			after:  &config.WorkflowStateRetentionPolicy{Failed: d(time.Hour), Completed: d(time.Second)},
			row:    true,
		},
		"a kept reused ID still deletes the previous run's reminder": {
			before:     &config.WorkflowStateRetentionPolicy{AnyTerminal: d(time.Hour), Workflows: keepOrder},
			after:      &config.WorkflowStateRetentionPolicy{AnyTerminal: d(time.Second)},
			generation: 2,
			row:        true,
			wantDelete: true,
		},
		"a kept reused ID deletes nothing once no policy is loaded": {
			before:     &config.WorkflowStateRetentionPolicy{AnyTerminal: d(time.Hour), Workflows: keepOrder},
			after:      nil,
			generation: 2,
			row:        true,
		},
		"no row while no policy is loaded: a policy added later applies": {
			before: nil,
			after:  &config.WorkflowStateRetentionPolicy{AnyTerminal: d(time.Second)},
			row:    false,
			want:   new(completedAt.Add(time.Second)),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store := new(retentionStore)
			actorState := store.fake()
			var (
				creates []*actorapi.CreateReminderRequest
				deletes []*actorapi.DeleteReminderRequest
			)
			reminders := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
				creates = append(creates, req)
				return nil
			}).WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
				deletes = append(deletes, req)
				return nil
			})
			orchestratorWith := func(policy *config.WorkflowStateRetentionPolicy) *orchestrator {
				return &orchestrator{
					factory: &factory{
						appID:              retentionTestAppID,
						actorType:          retentionTestWorkflowType,
						activityActorType:  retentionTestActivityType,
						retentionActorType: retentionTestRetentionerType,
						reminders:          reminders,
						actorState:         actorState,
						actorTypeBuilder:   common.NewActorTypeBuilder("default"),
						retentionPolicy:    policy,
					},
					actorID: actorID,
				}
			}

			// The run completes under the policy loaded before the reload.
			o := orchestratorWith(tc.before)
			state := wfenginestate.NewState(o.stateOptions())
			state.Generation = max(tc.generation, 1)
			state.AddToHistory(&backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.New(completedAt.Add(-time.Minute)), EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{Name: workflowName, WorkflowInstance: &protos.WorkflowInstance{InstanceId: actorID, ExecutionId: wrapperspb.String("e1")}},
			}})
			require.NoError(t, o.saveInternalState(t.Context(), state, nil))
			assert.False(t, store.has("retention"), "a running instance records no decision")
			state.AddToHistory(&backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.New(completedAt), EventType: &protos.HistoryEvent_ExecutionCompleted{
				ExecutionCompleted: &protos.ExecutionCompletedEvent{WorkflowStatus: completed},
			}})
			require.NoError(t, o.saveInternalState(t.Context(), state, nil))
			assert.Equal(t, tc.row, store.has("retention"))

			// A settle after the reload, from the stored state.
			o = orchestratorWith(tc.after)
			loaded, _, err := o.loadInternalState(t.Context())
			require.NoError(t, err)
			require.NotNil(t, loaded)
			require.True(t, runtimestate.IsCompleted(o.rstate))
			require.NoError(t, o.handleRetention(t.Context(), loaded, runtimestate.RuntimeStatus(o.rstate), completedAt))

			if tc.want == nil {
				assert.Empty(t, creates)
			} else {
				require.Len(t, creates, 1)
				assert.Equal(t, retentionTestRetentionerType, creates[0].ActorType)
				assert.Equal(t, tc.want.Format(time.RFC3339Nano), creates[0].DueTime)
			}
			if tc.wantDelete {
				require.Len(t, deletes, 1)
				assert.Equal(t, retentionReminderName, deletes[0].Name)
			} else {
				assert.Empty(t, deletes)
			}
		})
	}
}

// Test_retention_emptyInboxResettle drives the re-settle through a stray
// new-event reminder on a terminal instance, the empty-inbox path: the
// reminder is re-created at the recorded deadline, not the reloaded policy's.
func Test_retention_emptyInboxResettle(t *testing.T) {
	t.Parallel()

	const instanceID = "wf-resettle"
	completedAt := time.Now().Add(-time.Minute).UTC()
	history := terminalHistory(instanceID)
	history[len(history)-1].Timestamp = timestamppb.New(completedAt)

	store := new(retentionStore)
	actorState := store.fake()
	var creates []*actorapi.CreateReminderRequest
	hour, second := time.Hour, time.Second
	o := &orchestrator{
		factory: &factory{
			appID:              retentionTestAppID,
			actorType:          retentionTestWorkflowType,
			activityActorType:  retentionTestActivityType,
			retentionActorType: retentionTestRetentionerType,
			reminders: remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
				creates = append(creates, req)
				return nil
			}),
			actorState:       actorState,
			actorTypeBuilder: common.NewActorTypeBuilder("default"),
			retentionPolicy:  &config.WorkflowStateRetentionPolicy{AnyTerminal: &hour},
		},
		actorID: instanceID,
	}
	state := wfenginestate.NewState(o.stateOptions())
	for _, e := range history {
		state.AddToHistory(e)
	}
	require.NoError(t, o.saveInternalState(t.Context(), state, nil))
	require.True(t, store.has("retention"))

	// The policy is reloaded with a shorter TTL, then a stray reminder fires.
	o.retentionPolicy = &config.WorkflowStateRetentionPolicy{AnyTerminal: &second}
	o.invalidateCachedState()
	got, err := o.runWorkflow(t.Context(), &actorapi.Reminder{Name: "new-event-stray"})
	require.NoError(t, err)
	assert.Equal(t, todo.RunCompletedTrue, got)
	require.Len(t, creates, 1)
	assert.Equal(t, completedAt.Add(time.Hour).Format(time.RFC3339Nano), creates[0].DueTime)
}

// Test_retention_reusedIDOverwrites: reusing an instance ID deletes the
// previous run's decision, and the second run's completion records its own,
// from the policy loaded when it completed.
func Test_retention_reusedIDOverwrites(t *testing.T) {
	t.Parallel()

	const actorID = "wf-reused"
	first := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	second := first.Add(time.Hour)
	hour, twoHours := time.Hour, 2*time.Hour

	store := new(retentionStore)
	actorState := store.fake()
	var (
		creates []*actorapi.CreateReminderRequest
		deletes []*actorapi.DeleteReminderRequest
	)
	o := &orchestrator{
		factory: &factory{
			appID:              retentionTestAppID,
			actorType:          retentionTestWorkflowType,
			activityActorType:  retentionTestActivityType,
			retentionActorType: retentionTestRetentionerType,
			reminders: remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
				creates = append(creates, req)
				return nil
			}).WithDelete(func(_ context.Context, req *actorapi.DeleteReminderRequest) error {
				deletes = append(deletes, req)
				return nil
			}),
			actorState:       actorState,
			actorTypeBuilder: common.NewActorTypeBuilder("default"),
			retentionPolicy:  &config.WorkflowStateRetentionPolicy{AnyTerminal: &hour},
		},
		actorID: actorID,
	}
	run := func(state *wfenginestate.State, executionID string, completedAt time.Time) {
		state.AddToHistory(&backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.New(completedAt.Add(-time.Minute)), EventType: &protos.HistoryEvent_ExecutionStarted{
			ExecutionStarted: &protos.ExecutionStartedEvent{Name: "wf", WorkflowInstance: &protos.WorkflowInstance{InstanceId: actorID, ExecutionId: wrapperspb.String(executionID)}},
		}})
		state.AddToHistory(&backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.New(completedAt), EventType: &protos.HistoryEvent_ExecutionCompleted{
			ExecutionCompleted: &protos.ExecutionCompletedEvent{WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED},
		}})
		require.NoError(t, o.saveInternalState(t.Context(), state, nil))
	}
	stored := func() map[string]any {
		store.lock.Lock()
		defer store.lock.Unlock()
		var row map[string]any
		require.NoError(t, json.Unmarshal(store.rows["retention"], &row))
		return row
	}

	state := wfenginestate.NewState(o.stateOptions())
	run(state, "e1", first)
	assert.Equal(t, "e1", stored()["executionId"])

	// The ID is reused (createIfCompleted resets the state) and the policy
	// is reloaded before the second run completes.
	state.Reset()
	require.NoError(t, o.saveInternalState(t.Context(), state, nil))
	assert.False(t, store.has("retention"), "a reused ID drops the previous run's decision")
	o.retentionPolicy = &config.WorkflowStateRetentionPolicy{AnyTerminal: &twoHours}
	run(state, "e2", second)
	row := stored()
	assert.Equal(t, "e2", row["executionId"])
	assert.Equal(t, second.Add(twoHours).Format(time.RFC3339Nano), row["deadline"])

	o.invalidateCachedState()
	loaded, _, err := o.loadInternalState(t.Context())
	require.NoError(t, err)
	assert.Equal(t, uint64(2), loaded.Generation)
	require.NoError(t, o.handleRetention(t.Context(), loaded, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, second))
	require.Len(t, creates, 1)
	assert.Equal(t, second.Add(twoHours).Format(time.RFC3339Nano), creates[0].DueTime)
	var executionID wrapperspb.StringValue
	require.NoError(t, creates[0].Data.UnmarshalTo(&executionID))
	assert.Equal(t, "e2", executionID.GetValue())
	assert.Empty(t, deletes)
}

// Test_retention_tombstone: the tamper marker commits the run's completion,
// so it records the retention decision too, and a settle after a reload
// keeps that deadline.
func Test_retention_tombstone(t *testing.T) {
	t.Parallel()

	const actorID = "wf-tombstoned"
	hour, second := time.Hour, time.Second

	store := new(retentionStore)
	actorState := store.fake()
	var creates []*actorapi.CreateReminderRequest
	reminders := remindersfake.New().WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
		creates = append(creates, req)
		return nil
	})
	o := &orchestrator{
		factory: &factory{
			appID:              retentionTestAppID,
			actorType:          retentionTestWorkflowType,
			activityActorType:  retentionTestActivityType,
			retentionActorType: retentionTestRetentionerType,
			reminders:          reminders,
			actorState:         actorState,
			actorTypeBuilder:   common.NewActorTypeBuilder("default"),
			retentionPolicy:    &config.WorkflowStateRetentionPolicy{AnyTerminal: &hour},
		},
		actorID: actorID,
		signing: &signing.Signing{
			ActorID:           actorID,
			ActorType:         retentionTestWorkflowType,
			ActivityActorType: retentionTestActivityType,
			Reminders:         reminders,
		},
	}

	running := wfenginestate.NewState(o.stateOptions())
	running.AddToHistory(&backend.HistoryEvent{EventId: -1, Timestamp: timestamppb.Now(), EventType: &protos.HistoryEvent_ExecutionStarted{
		ExecutionStarted: &protos.ExecutionStartedEvent{Name: "wf", WorkflowInstance: &protos.WorkflowInstance{InstanceId: actorID, ExecutionId: wrapperspb.String("e1")}},
	}})
	require.NoError(t, o.saveInternalState(t.Context(), running, nil))
	require.False(t, store.has("retention"))

	failed, _, err := o.tombstoneTamperedState(t.Context(), o.stateOptions(), running, errors.New("tampered"))
	require.NoError(t, err)
	require.True(t, failed.HasTamperMarker())
	require.True(t, store.has("retention"), "the tamper marker's save records the decision")
	markedAt := failed.History[len(failed.History)-1].GetTimestamp().AsTime()

	o.retentionPolicy = &config.WorkflowStateRetentionPolicy{AnyTerminal: &second}
	o.invalidateCachedState()
	loaded, _, err := o.loadInternalState(t.Context())
	require.NoError(t, err)
	require.True(t, loaded.HasTamperMarker())
	require.NoError(t, o.handleRetention(t.Context(), loaded, protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED, markedAt))
	require.Len(t, creates, 1)
	assert.Equal(t, markedAt.Add(time.Hour).Format(time.RFC3339Nano), creates[0].DueTime)
}
