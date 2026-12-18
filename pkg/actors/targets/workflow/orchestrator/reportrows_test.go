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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	remindersfake "github.com/dapr/dapr/pkg/actors/reminders/fake"

	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/kit/ptr"
)

// A purge deletes the report rows of the tasks the instance ran on its own
// app, and leaves those of tasks sent to another app, whose rows it cannot
// reach.
func Test_purgeLocalReportRows(t *testing.T) {
	scheduled := func(id int32, target *string) *backend.HistoryEvent {
		e := &backend.HistoryEvent{
			EventId:   id,
			EventType: &protos.HistoryEvent_TaskScheduled{TaskScheduled: &protos.TaskScheduledEvent{Name: "act"}},
		}
		if target != nil {
			e.Router = &protos.TaskRouter{SourceAppID: "app", TargetAppID: target}
		}
		return e
	}
	state := &wfenginestate.State{History: []*backend.HistoryEvent{
		scheduled(0, nil),
		{EventId: 1, EventType: &protos.HistoryEvent_TimerCreated{TimerCreated: &protos.TimerCreatedEvent{}}},
		scheduled(2, ptr.Of("app")),
		scheduled(3, ptr.Of("other")),
	}}

	var got []int32
	o := &orchestrator{
		factory: &factory{
			appID: "app",
			purgeReportRows: func(instanceID string, taskIDs []int32, purgedAt time.Time) {
				assert.Equal(t, "wf", instanceID)
				assert.WithinDuration(t, time.Now(), purgedAt, time.Minute)
				got = taskIDs
			},
		},
		actorID: "wf",
	}
	o.purgeLocalReportRows(state)
	assert.Equal(t, []int32{0, 2}, got)

	o.purgeReportRows = nil
	o.purgeLocalReportRows(state)
}

// A recursive purge, as the remote app of a cross-app purge runs it, also has
// the rows of the instance's tasks on this app deleted.
func Test_recursivePurge_purgesReportRows(t *testing.T) {
	h := newWakeHarness(t, "wf-recursive", true)
	h.primeRunning(t, "wf-recursive", 4)
	h.persist(t)

	var got []int32
	h.orch.purgeReportRows = func(instanceID string, taskIDs []int32, _ time.Time) {
		assert.Equal(t, "wf-recursive", instanceID)
		got = taskIDs
	}
	// Under the turn lock, as InvokeMethod calls it.
	unlock, err := h.orch.lock.ContextLock(t.Context())
	require.NoError(t, err)
	_, err = h.orch.recursivePurgeWorkflowState(t.Context(), map[string]*internalsv1pb.ListStringValue{
		todo.MetadataPurgeForce: {Values: []string{"true"}},
	})
	unlock()
	require.NoError(t, err)
	assert.Equal(t, []int32{4}, got)
}

// A purge whose reminder deletes fail after the instance's rows were deleted
// still has the report rows deleted: a retry of the purge finds no instance.
func Test_purge_reminderDeleteFailsPurgesReportRows(t *testing.T) {
	h := newWakeHarness(t, "wf-remfail", true)
	h.primeRunning(t, "wf-remfail", 4)
	h.persist(t)
	h.fact.reminders = remindersfake.New().WithDeleteByActorID(func(context.Context, *actorapi.DeleteRemindersByActorIDRequest) error {
		return status.Error(codes.InvalidArgument, "reminder delete refused")
	})

	var got []int32
	h.orch.purgeReportRows = func(_ string, taskIDs []int32, _ time.Time) {
		got = taskIDs
	}
	unlock, err := h.orch.lock.ContextLock(t.Context())
	require.NoError(t, err)
	_, err = h.orch.recursivePurgeWorkflowState(t.Context(), map[string]*internalsv1pb.ListStringValue{
		todo.MetadataPurgeForce: {Values: []string{"true"}},
	})
	unlock()
	require.Error(t, err)
	assert.Equal(t, []int32{4}, got)
}
