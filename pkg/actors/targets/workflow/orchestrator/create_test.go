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
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/reminders"
	remindersfake "github.com/dapr/dapr/pkg/actors/reminders/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	actorstate "github.com/dapr/dapr/pkg/actors/state"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
)

// testETag is the etag the fake state store hands back in these tests.
const testETag = "etag"

// createHarness captures every state save and reminder create in a single
// ordered operation log so tests can assert save-before-create ordering.
type createHarness struct {
	lock    sync.Mutex
	ops     []string
	creates []*actorapi.CreateReminderRequest
	saved   bool

	createErr error
	// createHook, when set, runs before every reminder create; a non-nil
	// error is returned to the caller without recording the op.
	createHook func(context.Context, *actorapi.CreateReminderRequest) error

	// armedReminder, when non-nil, is returned by the reminders Get fake:
	// the pending start's scheduler reminder exists. Nil means missing.
	armedReminder *actorapi.Reminder
	// getErr, when non-nil, is returned by the reminders Get fake: the
	// scheduler could not be reached to check the reminder.
	getErr error

	// storedMeta, when set, answers metadata-row reads until the first save:
	// what the store holds for an instance primed into the cache, or nil
	// data for one deleted underneath it.
	storedMeta func() (*actorapi.StateResponse, error)
	// storedBulk answers bulk reads: the rows a reload loads.
	storedBulk actorapi.BulkStateResponse
	// refreshErr, when set, fails the metadata read after a save.
	refreshErr error

	orch *orchestrator
}

func newCreateHarness(t *testing.T, instanceID string) *createHarness {
	t.Helper()

	h := new(createHarness)

	fakeRems := remindersfake.New().
		WithCreate(func(ctx context.Context, req *actorapi.CreateReminderRequest) error {
			h.lock.Lock()
			defer h.lock.Unlock()
			if h.createHook != nil {
				if err := h.createHook(ctx, req); err != nil {
					return err
				}
			}
			if h.createErr != nil {
				return h.createErr
			}
			h.ops = append(h.ops, "create:"+req.Name)
			h.creates = append(h.creates, req)
			return nil
		}).
		WithGet(func(context.Context, *actorapi.GetReminderRequest) (*actorapi.Reminder, error) {
			h.lock.Lock()
			defer h.lock.Unlock()
			if h.getErr != nil {
				return nil, h.getErr
			}
			return h.armedReminder, nil
		})

	fakeState := statefake.New().
		WithGetFn(func(_ context.Context, req *actorapi.GetStateRequest, _ bool) (*actorapi.StateResponse, error) {
			h.lock.Lock()
			defer h.lock.Unlock()
			// No stored state until the first save: fresh instance. After a
			// save the metadata row exists, as the post-save etag refresh
			// expects.
			if !h.saved && h.storedMeta != nil && req.Key == wfenginestate.MetadataKey {
				return h.storedMeta()
			}
			if h.saved && h.refreshErr != nil && req.Key == wfenginestate.MetadataKey {
				return nil, h.refreshErr
			}
			if h.saved && req.Key == wfenginestate.MetadataKey {
				etag := testETag
				return &actorapi.StateResponse{Data: []byte{1}, ETag: &etag}, nil
			}
			return &actorapi.StateResponse{}, nil
		}).
		WithGetBulkFn(func(context.Context, *actorapi.GetBulkStateRequest, bool) (actorapi.BulkStateResponse, error) {
			h.lock.Lock()
			defer h.lock.Unlock()
			if h.storedBulk == nil {
				return actorapi.BulkStateResponse{}, nil
			}
			return h.storedBulk, nil
		}).
		WithTransactionalStateOperationFn(func(context.Context, bool, *actorapi.TransactionalRequest, bool) error {
			h.lock.Lock()
			defer h.lock.Unlock()
			h.ops = append(h.ops, "save")
			h.saved = true
			return nil
		})

	actors := fake.New().
		WithReminders(func(context.Context) (reminders.Interface, error) {
			return fakeRems, nil
		}).
		WithState(func(context.Context) (actorstate.Interface, error) {
			return fakeState, nil
		})

	fact, err := New(t.Context(), Options{
		AppID:             "testapp",
		Namespace:         "default",
		WorkflowActorType: "dapr.internal.default.testapp.workflow",
		ActivityActorType: "dapr.internal.default.testapp.activity",
		ActorTypeBuilder:  common.NewActorTypeBuilder("default"),
		Actors:            actors,
	})
	require.NoError(t, err)

	h.orch = fact.GetOrCreate(instanceID).(*orchestrator)

	return h
}

func startEventFor(instanceID string, ts time.Time, mutate func(*protos.ExecutionStartedEvent)) *backend.HistoryEvent {
	es := &protos.ExecutionStartedEvent{
		Name:  "TestWorkflow",
		Input: wrapperspb.String(`"in"`),
		WorkflowInstance: &protos.WorkflowInstance{
			InstanceId: instanceID,
		},
	}
	if mutate != nil {
		mutate(es)
	}
	return &backend.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.New(ts),
		EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: es},
	}
}

// primePendingStart primes the orchestrator with a saved-but-never-run state:
// empty history, the given events in the inbox.
func (h *createHarness) primePendingStart(savedStart *backend.HistoryEvent, extraInbox ...*backend.HistoryEvent) *wfenginestate.State {
	state := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		Namespace:         "default",
		WorkflowActorType: "dapr.internal.default.testapp.workflow",
		ActivityActorType: "dapr.internal.default.testapp.activity",
	})
	state.AddToInbox(savedStart)
	for _, e := range extraInbox {
		state.AddToInbox(e)
	}

	h.orch.state = state
	cachedID := executionIDOf(h.orch.getExecutionStartedEvent(state))
	h.orch.cachedExecutionID = &cachedID
	h.orch.rstate = runtimestate.NewWorkflowRuntimeState(h.orch.actorID, nil, nil)
	h.orch.ometa = h.orch.ometaFromState(h.orch.rstate, savedStart.GetExecutionStarted())
	return state
}

func createRequest(startEvent *backend.HistoryEvent) *backend.CreateWorkflowInstanceRequest {
	return &backend.CreateWorkflowInstanceRequest{StartEvent: startEvent}
}

func Test_scheduleWorkflowStart_savesBeforeReminderCreate(t *testing.T) {
	const instanceID = "test-start-order"

	ts := time.Now()
	h := newCreateHarness(t, instanceID)

	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(startEventFor(instanceID, ts, nil))))

	h.lock.Lock()
	defer h.lock.Unlock()
	wantName := "start-es-" + strconv.Itoa(int(ts.UnixNano()))
	require.Equal(t, []string{"save", "create:" + wantName}, h.ops,
		"the inbox must be durably saved before the start reminder is created")

	require.Len(t, h.creates, 1)
	got := h.creates[0]
	assert.Equal(t, "dapr.internal.default.testapp.workflow", got.ActorType)
	assert.Equal(t, instanceID, got.ActorID)
	assert.Equal(t, ts.UTC().Format(time.RFC3339Nano), got.DueTime)

	require.Len(t, h.orch.state.Inbox, 1)
	assert.NotNil(t, h.orch.state.Inbox[0].GetExecutionStarted())
}

// Test_createWorkflowInstance_sinkGetsStartTags proves the event sink is handed
// the run's start-event tags on the save that creates the run, before any of
// its code has run, so a view written from that first save can carry them.
func Test_createWorkflowInstance_sinkGetsStartTags(t *testing.T) {
	const instanceID = "test-start-tags"

	h := newCreateHarness(t, instanceID)
	var (
		gotMeta *backend.WorkflowMetadata
		gotTags map[string]string
	)
	h.orch.eventSink = func(ometa *backend.WorkflowMetadata, tags map[string]string) {
		gotMeta, gotTags = ometa, tags
	}

	tags := map[string]string{"team": "payments"}
	start := startEventFor(instanceID, time.Now(), func(es *protos.ExecutionStartedEvent) {
		es.Tags = tags
	})
	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(start)))

	require.NotNil(t, gotMeta, "the save that creates the run reaches the sink")
	assert.Equal(t, instanceID, gotMeta.GetInstanceId())
	assert.Equal(t, tags, gotTags)
}

func Test_scheduleWorkflowStart_honorsScheduledStartTimestamp(t *testing.T) {
	const instanceID = "test-start-delayed"

	ts := time.Now()
	delayed := ts.Add(time.Hour)
	h := newCreateHarness(t, instanceID)

	start := startEventFor(instanceID, ts, func(es *protos.ExecutionStartedEvent) {
		es.ScheduledStartTimestamp = timestamppb.New(delayed)
	})
	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(start)))

	h.lock.Lock()
	defer h.lock.Unlock()
	require.Len(t, h.creates, 1)
	assert.Equal(t, delayed.UTC().Format(time.RFC3339Nano), h.creates[0].DueTime,
		"delayed starts must keep the future due time")
}

func Test_scheduleWorkflowStart_reminderCreateFailureReturnsErrorAfterSave(t *testing.T) {
	const instanceID = "test-start-create-fails"

	h := newCreateHarness(t, instanceID)
	h.createErr = errors.New("scheduler exploded")

	err := h.orch.createWorkflowInstance(t.Context(), createRequest(startEventFor(instanceID, time.Now(), nil)))
	require.ErrorContains(t, err, "scheduler exploded")

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Equal(t, []string{"save"}, h.ops,
		"the save must have happened; the create failure surfaces to the caller for retry")
	require.Len(t, h.orch.state.Inbox, 1)
	assert.NotNil(t, h.orch.state.Inbox[0].GetExecutionStarted(),
		"the ExecutionStarted inbox row is durable, recoverable via the pending-start path")
}

func Test_createWorkflowInstance_pendingStartReassertsByDeterministicName(t *testing.T) {
	const instanceID = "test-pending-reassert"

	savedTS := time.Now().Add(-time.Minute)
	h := newCreateHarness(t, instanceID)
	h.primePendingStart(startEventFor(instanceID, savedTS, nil))

	// A client retry of the same logical create regenerates timestamp (and
	// ExecutionId); the re-assert must derive the name from the SAVED event.
	incoming := startEventFor(instanceID, time.Now(), nil)
	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))

	h.lock.Lock()
	defer h.lock.Unlock()
	wantName := "start-es-" + strconv.Itoa(int(savedTS.UnixNano()))
	require.Equal(t, []string{"create:" + wantName}, h.ops,
		"pending-start re-drive must re-assert exactly one reminder named from the saved event, with no state save")
	assert.Len(t, h.orch.state.Inbox, 1, "no duplicate inbox append")
}

func Test_createWorkflowInstance_pendingStartWithArmedReminderAlreadyExists(t *testing.T) {
	const instanceID = "test-pending-armed"

	// The pending start's scheduler reminder exists: this is a healthy
	// concurrent duplicate create of an identical workflow (the reuse race),
	// NOT a stranded start. The duplicate must keep failing with
	// AlreadyExists and must not re-assert anything.
	h := newCreateHarness(t, instanceID)
	h.primePendingStart(startEventFor(instanceID, time.Now().Add(-time.Minute), nil))
	h.armedReminder = &actorapi.Reminder{Name: "start-es-1"}

	incoming := startEventFor(instanceID, time.Now(), nil)
	err := h.orch.createWorkflowInstance(t.Context(), createRequest(incoming))
	require.Error(t, err)
	assert.Equal(t, codes.AlreadyExists, status.Code(err))

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Empty(t, h.ops, "an armed pending start must not be re-driven or saved")
}

func Test_createWorkflowInstance_pendingStartParentWithArmedReminderNoop(t *testing.T) {
	const instanceID = "test-pending-parent-armed"

	parent := func(es *protos.ExecutionStartedEvent) {
		es.ParentInstance = &protos.ParentInstanceInfo{
			TaskScheduledId:  3,
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "parent-1"},
		}
	}

	h := newCreateHarness(t, instanceID)
	h.primePendingStart(startEventFor(instanceID, time.Now().Add(-time.Minute), parent))
	h.armedReminder = &actorapi.Reminder{Name: "start-es-1"}

	// The duplicate child creation is ignored as before; with the reminder
	// armed there is nothing to re-drive.
	incoming := startEventFor(instanceID, time.Now(), parent)
	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Empty(t, h.ops)
}

func Test_createWorkflowInstance_pendingStartMismatchAlreadyExists(t *testing.T) {
	const instanceID = "test-pending-mismatch"

	for name, mutate := range map[string]func(*protos.ExecutionStartedEvent){
		"different name":  func(es *protos.ExecutionStartedEvent) { es.Name = "OtherWorkflow" },
		"different input": func(es *protos.ExecutionStartedEvent) { es.Input = wrapperspb.String(`"other"`) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newCreateHarness(t, instanceID)
			h.primePendingStart(startEventFor(instanceID, time.Now().Add(-time.Minute), nil))

			incoming := startEventFor(instanceID, time.Now(), mutate)
			err := h.orch.createWorkflowInstance(t.Context(), createRequest(incoming))
			require.Error(t, err)
			assert.Equal(t, codes.AlreadyExists, status.Code(err))

			h.lock.Lock()
			defer h.lock.Unlock()
			assert.Empty(t, h.ops, "a conflicting create must not re-assert or save anything")
		})
	}
}

func Test_createWorkflowInstance_pendingStartSameParentReasserts(t *testing.T) {
	const instanceID = "test-pending-parent"

	parent := func(es *protos.ExecutionStartedEvent) {
		es.ParentInstance = &protos.ParentInstanceInfo{
			TaskScheduledId:  3,
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "parent-1"},
		}
	}

	savedTS := time.Now().Add(-time.Minute)
	h := newCreateHarness(t, instanceID)
	h.primePendingStart(startEventFor(instanceID, savedTS, parent))

	// The parent re-executes and re-issues the child creation with a fresh
	// timestamp: the pending-start child must be re-driven, not ignored.
	incoming := startEventFor(instanceID, time.Now(), parent)
	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))

	h.lock.Lock()
	defer h.lock.Unlock()
	wantName := "start-es-" + strconv.Itoa(int(savedTS.UnixNano()))
	require.Equal(t, []string{"create:" + wantName}, h.ops)
}

// parentWithExec returns a startEventFor mutate hook attaching a
// ParentInstanceInfo whose WorkflowInstance carries the given ExecutionId, or
// none when execID is empty.
func parentWithExec(execID string) func(*protos.ExecutionStartedEvent) {
	return func(es *protos.ExecutionStartedEvent) {
		pi := &protos.ParentInstanceInfo{
			TaskScheduledId:  3,
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "parent-1"},
		}
		if execID != "" {
			pi.WorkflowInstance.ExecutionId = wrapperspb.String(execID)
		}
		es.ParentInstance = pi
	}
}

func Test_createWorkflowInstance_sameParentSameExecutionDedups(t *testing.T) {
	const instanceID = "test-parent-same-exec"

	h := newCreateHarness(t, instanceID)
	h.primePendingStart(startEventFor(instanceID, time.Now().Add(-time.Minute), parentWithExec("exec-a")))
	h.armedReminder = &actorapi.Reminder{Name: "start-es-1"}

	// A crash-replay duplicate carries the same parent ExecutionId and is
	// ignored exactly as when no ExecutionId is present at all.
	incoming := startEventFor(instanceID, time.Now(), parentWithExec("exec-a"))
	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Empty(t, h.ops)
}

func Test_createWorkflowInstance_parentExecutionMismatchAlreadyExists(t *testing.T) {
	const instanceID = "test-parent-exec-mismatch"

	// A differing parent ExecutionId means the parent continued-as-new (or was
	// recreated) and scheduled a genuinely new child colliding with a live
	// child of a previous execution. It must fail with AlreadyExists so the
	// parent's child task is faulted, never silently deduplicated. The
	// reminder-missing variant proves the pending-start re-drive gate does not
	// resurrect the OLD execution's start either.
	for name, armed := range map[string]*actorapi.Reminder{
		"reminder armed":   {Name: "start-es-1"},
		"reminder missing": nil,
	} {
		t.Run(name, func(t *testing.T) {
			h := newCreateHarness(t, instanceID)
			h.primePendingStart(startEventFor(instanceID, time.Now().Add(-time.Minute), parentWithExec("exec-a")))
			h.armedReminder = armed

			incoming := startEventFor(instanceID, time.Now(), parentWithExec("exec-b"))
			err := h.orch.createWorkflowInstance(t.Context(), createRequest(incoming))
			require.Error(t, err)
			assert.Equal(t, codes.AlreadyExists, status.Code(err))
			assert.Contains(t, err.Error(), "already exists")
			assert.Contains(t, err.Error(), "previous execution")

			h.lock.Lock()
			defer h.lock.Unlock()
			assert.Empty(t, h.ops, "a colliding create from a new parent execution must not save or re-arm the old execution's start")
		})
	}
}

func Test_createWorkflowInstance_parentExecutionNilEitherSideDedups(t *testing.T) {
	const instanceID = "test-parent-exec-nil"

	// A missing ExecutionId on either side (older persisted state, rerun-path
	// creations that omit it) must keep today's conservative dedup.
	for name, execs := range map[string]struct{ saved, incoming string }{
		"saved set, incoming nil": {saved: "exec-a", incoming: ""},
		"saved nil, incoming set": {saved: "", incoming: "exec-b"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCreateHarness(t, instanceID)
			h.primePendingStart(startEventFor(instanceID, time.Now().Add(-time.Minute), parentWithExec(execs.saved)))
			h.armedReminder = &actorapi.Reminder{Name: "start-es-1"}

			incoming := startEventFor(instanceID, time.Now(), parentWithExec(execs.incoming))
			require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))

			h.lock.Lock()
			defer h.lock.Unlock()
			assert.Empty(t, h.ops)
		})
	}
}

func Test_sameParentExecution(t *testing.T) {
	pi := func(execID string) *protos.ParentInstanceInfo {
		p := &protos.ParentInstanceInfo{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "parent-1"},
		}
		if execID != "" {
			p.WorkflowInstance.ExecutionId = wrapperspb.String(execID)
		}
		return p
	}

	tests := map[string]struct {
		existing *protos.ParentInstanceInfo
		incoming *protos.ParentInstanceInfo
		want     bool
	}{
		"both nil":  {existing: pi(""), incoming: pi(""), want: true},
		"a nil":     {existing: pi(""), incoming: pi("x"), want: true},
		"b nil":     {existing: pi("x"), incoming: pi(""), want: true},
		"equal":     {existing: pi("x"), incoming: pi("x"), want: true},
		"different": {existing: pi("x"), incoming: pi("y"), want: false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, sameParentExecution(tc.existing, tc.incoming))
		})
	}
}

func Test_createWorkflowInstance_pendingStartWithRaisedEventStillReasserts(t *testing.T) {
	const instanceID = "test-pending-raised"

	savedTS := time.Now().Add(-time.Minute)
	h := newCreateHarness(t, instanceID)
	h.primePendingStart(
		startEventFor(instanceID, savedTS, nil),
		&backend.HistoryEvent{
			EventId:   -1,
			Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_EventRaised{
				EventRaised: &protos.EventRaisedEvent{Name: "early"},
			},
		},
	)

	incoming := startEventFor(instanceID, time.Now(), nil)
	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))

	h.lock.Lock()
	defer h.lock.Unlock()
	wantName := "start-es-" + strconv.Itoa(int(savedTS.UnixNano()))
	require.Equal(t, []string{"create:" + wantName}, h.ops,
		"a pre-start RaiseEvent in the inbox must not prevent the pending-start re-drive")
}

func Test_createWorkflowInstance_completedChildWithPendingNotification(t *testing.T) {
	const instanceID = "test-pending-child"

	prime := func(t *testing.T) *createHarness {
		h := newCreateHarness(t, instanceID)
		start := startEventFor(instanceID, time.Now().Add(-time.Minute), parentWithExec("exec-a"))
		state := wfenginestate.NewState(wfenginestate.Options{
			AppID:             "testapp",
			Namespace:         "default",
			WorkflowActorType: "dapr.internal.default.testapp.workflow",
			ActivityActorType: "dapr.internal.default.testapp.activity",
		})
		state.AddToHistory(start)
		state.AddToHistory(&backend.HistoryEvent{
			EventId: -1, Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_ExecutionCompleted{ExecutionCompleted: &protos.ExecutionCompletedEvent{
				WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED,
			}},
		})
		state.SetParentNotifyPending(true)
		h.orch.state = state
		cachedID := executionIDOf(h.orch.getExecutionStartedEvent(state))
		h.orch.cachedExecutionID = &cachedID
		h.orch.rstate = runtimestate.NewWorkflowRuntimeState(h.orch.actorID, nil, state.History)
		h.orch.ometa = h.orch.ometaFromState(h.orch.rstate, start.GetExecutionStarted())
		return h
	}

	t.Run("the creating parent's replay is a no-op", func(t *testing.T) {
		h := prime(t)
		incoming := startEventFor(instanceID, time.Now(), parentWithExec("exec-a"))
		require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))
		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Empty(t, h.ops, "no reset, no new start")
	})

	t.Run("the creating parent's replay after delivery owes the completion again", func(t *testing.T) {
		h := prime(t)
		h.orch.state.SetParentNotifyPending(false)
		h.orch.state.ResetChangeTracking()
		incoming := startEventFor(instanceID, time.Now(), parentWithExec("exec-a"))
		require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))
		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Equal(t, []string{"save", "create:" + reminderNameParentNotify}, h.ops,
			"a parent re-dispatching the creation never committed it, so a delivered completion was dropped: re-arm and re-send, do not re-run the child")
		assert.True(t, h.orch.state.ParentNotifyPending)
	})

	// The child completed while one of its activity results was still
	// outstanding. The parent re-dispatching the creation of this child (its
	// turn was retried before it was saved) reuses nothing, so the guard
	// against reusing the instance ID must not refuse it. Refused, the
	// parent's turn fails on every retry while the result never arrives.
	t.Run("the creating parent's replay is a no-op while an activity result is awaited", func(t *testing.T) {
		h := prime(t)
		h.orch.activityResultAwaited.Store(true)
		incoming := startEventFor(instanceID, time.Now(), parentWithExec("exec-a"))
		require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))
		assert.True(t, h.orch.activityResultAwaited.Load(), "the replay settled no result")
		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Empty(t, h.ops, "no reset, no new start")
	})

	t.Run("a later execution of the parent cannot recreate the id while an activity result is awaited", func(t *testing.T) {
		h := prime(t)
		h.orch.activityResultAwaited.Store(true)
		incoming := startEventFor(instanceID, time.Now(), parentWithExec("exec-b"))
		require.Error(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))
		assert.True(t, h.orch.state.ParentNotifyPending)
		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Empty(t, h.ops)
	})

	t.Run("a later execution of the parent recreates the id, acknowledging the completion", func(t *testing.T) {
		h := prime(t)
		incoming := startEventFor(instanceID, time.Now(), parentWithExec("exec-b"))
		require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))
		assert.False(t, h.orch.state.ParentNotifyPending, "the recreate's save clears the marker")
		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Contains(t, h.ops, "save")
	})

	t.Run("a later execution naming the local app recreates the id of a child saved without one", func(t *testing.T) {
		h := prime(t)
		localApp := "testapp"
		incoming := startEventFor(instanceID, time.Now(), func(es *protos.ExecutionStartedEvent) {
			parentWithExec("exec-b")(es)
			es.ParentInstance.AppID = &localApp
		})
		require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))
		assert.False(t, h.orch.state.ParentNotifyPending, "the recreate's save clears the marker")
	})

	otherApp := "otherapp"
	for name, mutate := range map[string]func(*protos.ExecutionStartedEvent){
		"a client": nil,
		"another parent": func(es *protos.ExecutionStartedEvent) {
			parentWithExec("exec-b")(es)
			es.ParentInstance.WorkflowInstance.InstanceId = "parent-2"
		},
		"another app's parent": func(es *protos.ExecutionStartedEvent) {
			parentWithExec("exec-b")(es)
			es.ParentInstance.AppID = &otherApp
		},
	} {
		t.Run(name+" creation is refused, retryably, until the parent acknowledged", func(t *testing.T) {
			h := prime(t)
			incoming := startEventFor(instanceID, time.Now(), mutate)
			err := h.orch.createWorkflowInstance(t.Context(), createRequest(incoming))
			require.Error(t, err)
			// The actor router must not retry the refusal inside the creating
			// turn, which holds the caller's lock.
			assert.False(t, router.IsRetryableRemoteError(err),
				"the refusal must not be retried by the actor router under the caller's lock, got %s", status.Code(err))
			assert.Equal(t, codes.Aborted, status.Code(err))
			h.lock.Lock()
			defer h.lock.Unlock()
			assert.Empty(t, h.ops)
		})
	}
}

func Test_scheduleWorkflowStart_claimCancelledCreateArmsDetached(t *testing.T) {
	const instanceID = "test-start-claim-cancelled"

	// The placement claim context is cancelled by a dissemination round while
	// the create is retrying against an unreachable scheduler: the inbox row
	// is committed, so the create must be handed to a detached retry on the
	// runtime lifetime and still complete.
	h := newCreateHarness(t, instanceID)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls int
	h.createHook = func(cctx context.Context, _ *actorapi.CreateReminderRequest) error {
		calls++
		if calls == 1 {
			cancel()
			return status.Error(codes.Unavailable, "scheduler unreachable")
		}
		return nil
	}

	startTS := time.Now()
	err := h.orch.createWorkflowInstance(ctx, createRequest(startEventFor(instanceID, startTS, nil)))
	require.ErrorIs(t, err, context.Canceled, "the caller still sees the failure: the create is not acknowledged before a driver exists")

	h.orch.detached.Wait()

	h.lock.Lock()
	defer h.lock.Unlock()
	wantName := "start-es-" + strconv.Itoa(int(startTS.UnixNano()))
	assert.Equal(t, []string{"save", "create:" + wantName}, h.ops,
		"the detached retry must create the start reminder by its deterministic name after the save")
	assert.Equal(t, 2, calls)
}

func Test_scheduleWorkflowStart_permanentCreateFailureDoesNotArmDetached(t *testing.T) {
	const instanceID = "test-start-permanent"

	h := newCreateHarness(t, instanceID)
	h.createErr = status.Error(codes.InvalidArgument, "malformed")

	err := h.orch.createWorkflowInstance(t.Context(), createRequest(startEventFor(instanceID, time.Now(), nil)))
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	h.orch.detached.Wait()

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Equal(t, []string{"save"}, h.ops, "a permanent request error is not retried detached")
	assert.False(t, h.orch.detached.InFlight(h.orch.actorType+"||"+instanceID+"||start-es-1"))
}

func Test_armReminderDetached_dedupsInflightName(t *testing.T) {
	const instanceID = "test-arm-dedup"

	h := newCreateHarness(t, instanceID)
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	h.createHook = func(context.Context, *actorapi.CreateReminderRequest) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return nil
	}

	start := time.Now()
	h.orch.armReminderDetached("start-es-1", start, "TestWorkflow", startStillPending("start-es-1"), "")
	<-entered
	// Hand-offs while the first create is in flight collapse onto it.
	h.orch.armReminderDetached("start-es-1", start, "TestWorkflow", startStillPending("start-es-1"), "")
	h.orch.armReminderDetached("start-es-1", start, "TestWorkflow", startStillPending("start-es-1"), "")
	close(release)

	h.orch.detached.Wait()

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Equal(t, []string{"create:start-es-1"}, h.ops, "exactly one detached create per reminder name")
	assert.False(t, h.orch.detached.InFlight(h.orch.actorType+"||"+instanceID+"||start-es-1"), "the in-flight marker is cleared once the create completes")
}

func Test_createWorkflowInstance_pendingStartReminderCheckFailsOpen(t *testing.T) {
	const instanceID = "test-pending-get-fails"

	// The reminder-missing check needs a scheduler round-trip that fails in
	// exactly the outage that loses start reminders: the retry must re-assert
	// rather than abort the create.
	savedTS := time.Now().Add(-time.Minute)
	h := newCreateHarness(t, instanceID)
	h.primePendingStart(startEventFor(instanceID, savedTS, nil))
	h.getErr = status.Error(codes.Internal, "failed to get job: rpc error: code = Unavailable")

	incoming := startEventFor(instanceID, time.Now(), nil)
	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))

	h.lock.Lock()
	defer h.lock.Unlock()
	wantName := "start-es-" + strconv.Itoa(int(savedTS.UnixNano()))
	assert.Equal(t, []string{"create:" + wantName}, h.ops,
		"an inconclusive reminder check must re-assert from the saved event, not fail the create")
}

func Test_createWorkflowInstance_pendingStartSameParentReminderCheckFailsOpen(t *testing.T) {
	const instanceID = "test-pending-parent-get-fails"

	parent := func(es *protos.ExecutionStartedEvent) {
		es.ParentInstance = &protos.ParentInstanceInfo{
			TaskScheduledId:  3,
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "parent-1"},
		}
	}

	savedTS := time.Now().Add(-time.Minute)
	h := newCreateHarness(t, instanceID)
	h.primePendingStart(startEventFor(instanceID, savedTS, parent))
	h.getErr = status.Error(codes.Unavailable, "connection refused")

	incoming := startEventFor(instanceID, time.Now(), parent)
	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))

	h.lock.Lock()
	defer h.lock.Unlock()
	wantName := "start-es-" + strconv.Itoa(int(savedTS.UnixNano()))
	assert.Equal(t, []string{"create:" + wantName}, h.ops)
}

func Test_redriveOverduePendingStart(t *testing.T) {
	const instanceID = "test-redrive-overdue"

	t.Run("overdue pending start is re-driven once per grace", func(t *testing.T) {
		savedTS := time.Now().Add(-time.Minute)
		h := newCreateHarness(t, instanceID)
		state := h.primePendingStart(startEventFor(instanceID, savedTS, nil))

		h.orch.redriveOverduePendingStart(state)
		h.orch.redriveOverduePendingStart(state)
		h.orch.detached.Wait()

		h.lock.Lock()
		defer h.lock.Unlock()
		wantName := "start-es-" + strconv.Itoa(int(savedTS.UnixNano()))
		assert.Equal(t, []string{"create:" + wantName}, h.ops,
			"the saved event names the reminder; a second read within the grace does not re-assert")
	})

	t.Run("fresh pending start is left to its reminder", func(t *testing.T) {
		h := newCreateHarness(t, instanceID)
		state := h.primePendingStart(startEventFor(instanceID, time.Now(), nil))

		h.orch.redriveOverduePendingStart(state)
		h.orch.detached.Wait()

		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Empty(t, h.ops)
	})

	t.Run("delayed start is not overdue before its scheduled time", func(t *testing.T) {
		h := newCreateHarness(t, instanceID)
		state := h.primePendingStart(startEventFor(instanceID, time.Now().Add(-time.Hour), func(es *protos.ExecutionStartedEvent) {
			es.ScheduledStartTimestamp = timestamppb.New(time.Now().Add(time.Hour))
		}))

		h.orch.redriveOverduePendingStart(state)
		h.orch.detached.Wait()

		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Empty(t, h.ops)
	})

	t.Run("started instance is never re-driven", func(t *testing.T) {
		h := newCreateHarness(t, instanceID)
		state := h.primePendingStart(startEventFor(instanceID, time.Now().Add(-time.Minute), nil))
		state.AddToHistory(&backend.HistoryEvent{
			EventId:   -1,
			Timestamp: timestamppb.Now(),
			EventType: &protos.HistoryEvent_WorkflowStarted{WorkflowStarted: &protos.WorkflowStartedEvent{}},
		})

		h.orch.redriveOverduePendingStart(state)
		h.orch.detached.Wait()

		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Empty(t, h.ops)
	})
}

func Test_armDetachedOnCreateError_classification(t *testing.T) {
	const instanceID = "test-arm-classify"

	tests := map[string]struct {
		err  error
		arms bool
	}{
		"claim context cancelled":       {err: context.Canceled, arms: true},
		"wrapped context cancelled":     {err: errors.Join(errors.New("create"), context.Canceled), arms: true},
		"context deadline exceeded":     {err: context.DeadlineExceeded, arms: true},
		"grpc canceled":                 {err: status.Error(codes.Canceled, "context canceled"), arms: true},
		"grpc unavailable":              {err: status.Error(codes.Unavailable, "dial tcp"), arms: true},
		"grpc unknown (cron is closed)": {err: status.Error(codes.Unknown, "cron is closed"), arms: true},
		"grpc resource exhausted":       {err: status.Error(codes.ResourceExhausted, "database space exceeded"), arms: true},
		"grpc invalid argument":         {err: status.Error(codes.InvalidArgument, "bad name"), arms: false},
		"grpc not found":                {err: status.Error(codes.NotFound, "no actor"), arms: false},
		"local non-status error":        {err: errors.New("marshalling exploded"), arms: false},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newCreateHarness(t, instanceID)
			h.orch.armDetachedOnCreateError("start-es-1", time.Now(), "TestWorkflow", startStillPending("start-es-1"), test.err)
			h.orch.detached.Wait()

			h.lock.Lock()
			defer h.lock.Unlock()
			if test.arms {
				assert.Equal(t, []string{"create:start-es-1"}, h.ops)
			} else {
				assert.Empty(t, h.ops)
			}
		})
	}
}

func withExecutionID(execID string, more ...func(*protos.ExecutionStartedEvent)) func(*protos.ExecutionStartedEvent) {
	return func(es *protos.ExecutionStartedEvent) {
		if execID != "" {
			es.WorkflowInstance.ExecutionId = wrapperspb.String(execID)
		}
		for _, m := range more {
			m(es)
		}
	}
}

// primeHistory primes a started instance with the given history.
func (h *createHarness) primeHistory(events ...*backend.HistoryEvent) *wfenginestate.State {
	state := wfenginestate.NewState(wfenginestate.Options{
		AppID:             "testapp",
		Namespace:         "default",
		WorkflowActorType: "dapr.internal.default.testapp.workflow",
		ActivityActorType: "dapr.internal.default.testapp.activity",
	})
	for _, e := range events {
		state.AddToHistory(e)
	}
	h.orch.state = state
	cachedID := executionIDOf(h.orch.getExecutionStartedEvent(state))
	h.orch.cachedExecutionID = &cachedID
	h.orch.rstate = runtimestate.NewWorkflowRuntimeState(h.orch.actorID, nil, state.History)
	h.orch.ometa = h.orch.ometaFromState(h.orch.rstate, events[0].GetExecutionStarted())
	return state
}

func completedEvent() *backend.HistoryEvent {
	return &backend.HistoryEvent{
		EventId: -1, Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_ExecutionCompleted{ExecutionCompleted: &protos.ExecutionCompletedEvent{
			WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED,
		}},
	}
}

func Test_createWorkflowInstance_sameExecutionRetryPending(t *testing.T) {
	const instanceID = "test-retry-pending"

	t.Run("armed reminder answers success without re-driving", func(t *testing.T) {
		saved := startEventFor(instanceID, time.Now().Add(-time.Minute), withExecutionID("exec-1"))
		h := newCreateHarness(t, instanceID)
		h.primePendingStart(saved)
		h.armedReminder = &actorapi.Reminder{Name: "start-es-1"}

		require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(saved)))

		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Empty(t, h.ops, "a retry of the committed create must not save or re-arm")
	})

	t.Run("missing reminder is re-asserted from the saved event", func(t *testing.T) {
		savedTS := time.Now().Add(-time.Minute)
		saved := startEventFor(instanceID, savedTS, withExecutionID("exec-1"))
		h := newCreateHarness(t, instanceID)
		h.primePendingStart(saved)

		require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(saved)))

		h.lock.Lock()
		defer h.lock.Unlock()
		wantName := "start-es-" + strconv.Itoa(int(savedTS.UnixNano()))
		assert.Equal(t, []string{"create:" + wantName}, h.ops)
	})
}

func Test_createWorkflowInstance_pendingDifferentExecutionAlreadyExists(t *testing.T) {
	const instanceID = "test-retry-pending-other"

	h := newCreateHarness(t, instanceID)
	h.primePendingStart(startEventFor(instanceID, time.Now().Add(-time.Minute), withExecutionID("exec-1")))
	h.armedReminder = &actorapi.Reminder{Name: "start-es-1"}

	incoming := startEventFor(instanceID, time.Now(), withExecutionID("exec-2"))
	err := h.orch.createWorkflowInstance(t.Context(), createRequest(incoming))
	require.Error(t, err)
	assert.Equal(t, codes.AlreadyExists, status.Code(err))

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Empty(t, h.ops)
}

func Test_createWorkflowInstance_sameExecutionRetryRunning(t *testing.T) {
	const instanceID = "test-retry-running"

	start := startEventFor(instanceID, time.Now().Add(-time.Minute), withExecutionID("exec-1"))
	h := newCreateHarness(t, instanceID)
	h.primeHistory(start)

	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(start)))

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Empty(t, h.ops)
}

func Test_createWorkflowInstance_sameExecutionRetryCompletedNoop(t *testing.T) {
	const instanceID = "test-retry-completed"

	start := startEventFor(instanceID, time.Now().Add(-time.Minute), withExecutionID("exec-1"))
	h := newCreateHarness(t, instanceID)
	state := h.primeHistory(start, completedEvent())

	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(start)))

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Empty(t, h.ops, "a retry of the committed create must not recreate the completed workflow")
	assert.Len(t, state.History, 2, "the completed history must not be reset")
}

func Test_createWorkflowInstance_completedDifferentExecutionRecreates(t *testing.T) {
	const instanceID = "test-recreate-completed"

	for name, execID := range map[string]string{
		"different execution ID": "exec-2",
		"no execution ID":        "",
	} {
		t.Run(name, func(t *testing.T) {
			h := newCreateHarness(t, instanceID)
			h.primeHistory(startEventFor(instanceID, time.Now().Add(-time.Minute), withExecutionID("exec-1")), completedEvent())

			newTS := time.Now()
			incoming := startEventFor(instanceID, newTS, withExecutionID(execID))
			require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(incoming)))

			h.lock.Lock()
			defer h.lock.Unlock()
			wantName := "start-es-" + strconv.Itoa(int(newTS.UnixNano()))
			assert.Equal(t, []string{"save", "create:" + wantName}, h.ops)
		})
	}
}

func Test_createWorkflowInstance_enforceUniqueSameExecutionRetry(t *testing.T) {
	const instanceID = "test-retry-unique"

	uniqueRequest := func(e *backend.HistoryEvent) *backend.CreateWorkflowInstanceRequest {
		return &backend.CreateWorkflowInstanceRequest{StartEvent: e, EnforceUniqueInstanceId: true}
	}

	start := startEventFor(instanceID, time.Now().Add(-time.Minute), withExecutionID("exec-1"))

	t.Run("matching execution ID answers success", func(t *testing.T) {
		h := newCreateHarness(t, instanceID)
		h.primeHistory(start, completedEvent())
		require.NoError(t, h.orch.createWorkflowInstance(t.Context(), uniqueRequest(start)))

		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Empty(t, h.ops)
	})

	t.Run("different execution ID is refused", func(t *testing.T) {
		h := newCreateHarness(t, instanceID)
		h.primeHistory(start, completedEvent())
		incoming := startEventFor(instanceID, time.Now(), withExecutionID("exec-2"))
		err := h.orch.createWorkflowInstance(t.Context(), uniqueRequest(incoming))
		require.Error(t, err)
		assert.Equal(t, codes.AlreadyExists, status.Code(err))
	})
}

func Test_createWorkflowInstance_enforceUniqueCompletedChild(t *testing.T) {
	const instanceID = "test-unique-child"

	uniqueRequest := func(e *backend.HistoryEvent) *backend.CreateWorkflowInstanceRequest {
		return &backend.CreateWorkflowInstanceRequest{StartEvent: e, EnforceUniqueInstanceId: true}
	}

	start := startEventFor(instanceID, time.Now().Add(-time.Minute), withExecutionID("child-1", parentWithExec("exec-a")))

	t.Run("the creating parent's retry is not refused", func(t *testing.T) {
		h := newCreateHarness(t, instanceID)
		h.primeHistory(start, completedEvent())
		require.NoError(t, h.orch.createWorkflowInstance(t.Context(), uniqueRequest(start)))

		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Equal(t, []string{"save", "create:" + reminderNameParentNotify}, h.ops,
			"the retry must not reset the child, and still owes the parent its completion")
	})

	t.Run("another workflow is refused", func(t *testing.T) {
		h := newCreateHarness(t, instanceID)
		h.primeHistory(start, completedEvent())
		incoming := startEventFor(instanceID, time.Now(), withExecutionID("child-2"))
		err := h.orch.createWorkflowInstance(t.Context(), uniqueRequest(incoming))
		require.Error(t, err)
		assert.Equal(t, codes.AlreadyExists, status.Code(err))

		h.lock.Lock()
		defer h.lock.Unlock()
		assert.Empty(t, h.ops)
	})
}

func Test_createWorkflowInstance_completedChildSameExecutionNotifiesParent(t *testing.T) {
	const instanceID = "test-retry-child"

	start := startEventFor(instanceID, time.Now().Add(-time.Minute), withExecutionID("child-1", parentWithExec("exec-a")))
	h := newCreateHarness(t, instanceID)
	h.primeHistory(start, completedEvent())

	require.NoError(t, h.orch.createWorkflowInstance(t.Context(), createRequest(start)))

	h.lock.Lock()
	defer h.lock.Unlock()
	assert.Equal(t, []string{"save", "create:" + reminderNameParentNotify}, h.ops,
		"a child retry must still owe the parent its completion")
}

func Test_isSameExecutionRetry(t *testing.T) {
	es := func(execID string) *protos.ExecutionStartedEvent {
		return startEventFor("test-same-exec", time.Now(), withExecutionID(execID)).GetExecutionStarted()
	}

	tests := map[string]struct {
		saved    string
		incoming string
		want     bool
	}{
		"both nil":     {saved: "", incoming: "", want: false},
		"saved nil":    {saved: "", incoming: "x", want: false},
		"incoming nil": {saved: "x", incoming: "", want: false},
		"equal":        {saved: "x", incoming: "x", want: true},
		"different":    {saved: "x", incoming: "y", want: false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newCreateHarness(t, "test-same-exec")
			state := h.primePendingStart(startEventFor("test-same-exec", time.Now(), withExecutionID(tc.saved)))
			assert.Equal(t, tc.want, h.orch.isSameExecutionRetry(state, es(tc.incoming)))
		})
	}
}

// A start event without a workflow instance, or naming a parent without one,
// is refused before anything is stored: running it would crash the engine.
func Test_createWorkflowInstance_refusesMissingWorkflowInstance(t *testing.T) {
	const instanceID = "test-missing-instance"

	for name, mutate := range map[string]func(*protos.ExecutionStartedEvent){
		"no workflow instance": func(es *protos.ExecutionStartedEvent) {
			es.WorkflowInstance = nil
		},
		"parent without a workflow instance": func(es *protos.ExecutionStartedEvent) {
			es.ParentInstance = &protos.ParentInstanceInfo{TaskScheduledId: 1}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newCreateHarness(t, instanceID)
			err := h.orch.createWorkflowInstance(t.Context(), createRequest(startEventFor(instanceID, time.Now(), mutate)))
			require.ErrorContains(t, err, "missing workflow instance")
			assert.Empty(t, h.ops)
		})
	}
}
