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

// Package stagedops runs one workflow cluster with daprds that have the
// WorkflowsStagedOperations preview off next to daprds that have it on, each
// of its own app, and runs the same test steps against each mode as the
// subtests off and on.
package stagedops

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

// Outcome is what a caller sees from one operation.
type Outcome string

const (
	// Accepted: the call returned without an error.
	Accepted Outcome = "accepted"
	// NoWorker: the call failed with the error that no workflow worker is
	// connected for the app.
	NoWorker Outcome = "fails: no workflow worker is connected"
	// Blocks: the call did not return before its deadline.
	Blocks Outcome = "blocks until the deadline"
	// NotFound: the call failed because the instance does not exist.
	NotFound Outcome = "fails: instance not found"
	// AlreadyExists: the call failed because the instance already exists.
	AlreadyExists Outcome = "fails: instance already exists"
	// Unsupported: the call failed because the option combination is not
	// supported.
	Unsupported Outcome = "fails: not supported"
	// EtagMismatch: the call failed with an internal error because the state
	// changed under a workflow actor that still held the old state.
	EtagMismatch Outcome = "fails: etag mismatch"
)

// Runtime statuses as StatusOf reports them.
const (
	StatusPending    = "PENDING"
	StatusRunning    = "RUNNING"
	StatusCompleted  = "COMPLETED"
	StatusTerminated = "TERMINATED"
	StatusSuspended  = "SUSPENDED"
	StatusNotFound   = "NOT_FOUND"
)

// OpTimeout is the deadline of each operation. With the preview off, an
// operation which finds no worker fails once the actor not found retries
// (about five seconds) run out, well within it.
const OpTimeout = time.Second * 15

// Classify maps an operation's error to an Outcome. An error no constant
// covers is kept as its text, so the assertion shows it.
func Classify(err error) Outcome {
	switch {
	case err == nil:
		return Accepted
	case errors.Is(err, context.DeadlineExceeded), status.Code(err) == codes.DeadlineExceeded:
		return Blocks
	case strings.Contains(err.Error(), wferrors.ErrNoWorkerConnected.Error()):
		return NoWorker
	case errors.Is(err, api.ErrInstanceNotFound), status.Code(err) == codes.NotFound,
		strings.Contains(err.Error(), api.ErrInstanceNotFound.Error()):
		return NotFound
	case status.Code(err) == codes.AlreadyExists:
		return AlreadyExists
	case strings.Contains(err.Error(), "does not support"):
		return Unsupported
	case strings.Contains(err.Error(), "etag mismatch"):
		return EtagMismatch
	default:
		return Outcome("other error: " + err.Error())
	}
}

// Want returns off or on, for the mode.
func Want[T any](staged bool, off, on T) T {
	if staged {
		return on
	}
	return off
}

// Call runs op with a deadline of OpTimeout and returns its Outcome. With the
// preview on, a call which fails with no worker is retried until OpTimeout:
// a daprd turns into a fallback host a settle period after its worker leaves,
// and the placement tables which route to it reach the daprds a little later.
func Call(ctx context.Context, staged bool, op func(context.Context) error) Outcome {
	run := func() Outcome {
		octx, cancel := context.WithTimeout(ctx, OpTimeout)
		defer cancel()
		return Classify(op(octx))
	}

	got := run()
	deadline := time.Now().Add(OpTimeout)
	for staged && got == NoWorker && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return got
		case <-time.After(time.Millisecond * 100):
		}
		got = run()
	}
	return got
}

// Modes is embedded in a suite case. Its Setup runs one workflow cluster
// with one daprd with the preview off and one with it on; a case which needs
// more daprds per mode calls SetupN from its own Setup.
type Modes struct {
	wf      *workflow.Workflow
	perMode int
	all     [2]Mode
}

func (m *Modes) Setup(t *testing.T) []framework.Option {
	return m.SetupN(t, 1, nil)
}

// SetupN runs perMode daprds with the preview off, at indexes 0 to
// perMode-1, then perMode with it on. Each daprd is of its own app unless
// opts gives it an app ID. opts, if not nil, returns more options for the
// i-th daprd of a mode. With the preview on, each daprd turns into a fallback
// host a second after its app has no worker.
func (m *Modes) SetupN(t *testing.T, perMode int, opts func(staged bool, i int) []daprd.Option) []framework.Option {
	t.Helper()

	wopts := []workflow.Option{workflow.WithDaprds(2 * perMode)}
	for k, staged := range []bool{false, true} {
		for i := range perMode {
			index := k*perMode + i
			// Pinned per daprd, so the off mode stays off when
			// DAPR_INTEGRATION_WORKFLOW_STAGED turns the preview on.
			wopts = append(wopts, workflow.WithStagedOperationsN(index, staged))
			if staged {
				wopts = append(wopts, workflow.WithFallbackSettleN(t, index))
			}
			if opts != nil {
				wopts = append(wopts, workflow.WithDaprdOptions(index, opts(staged, i)...))
			}
		}
	}
	m.wf = workflow.New(t, wopts...)
	m.perMode = perMode
	m.all = [2]Mode{
		{Name: "off", WF: m.wf, first: 0},
		{Name: "on", Staged: true, WF: m.wf, first: perMode},
	}
	return []framework.Option{framework.WithProcesses(m.wf)}
}

// SetupSharedApp runs perMode daprds per mode as SetupN does, with each
// mode's daprds sharing one app ID: one app with several daprds, the
// workflow actor placed on one of them.
func (m *Modes) SetupSharedApp(t *testing.T, perMode int) []framework.Option {
	t.Helper()

	appIDs := map[bool]string{false: uuid.NewString(), true: uuid.NewString()}
	return m.SetupN(t, perMode, func(staged bool, _ int) []daprd.Option {
		return []daprd.Option{daprd.WithAppID(appIDs[staged])}
	})
}

// RunModes adds the shared workflows to every daprd, then runs fn as the
// subtests off and on. The two run at the same time: the modes are separate
// apps, and one after the other would not fit in the suite's time budget for
// a case.
func (m *Modes) RunModes(t *testing.T, ctx context.Context, fn func(t *testing.T, m Mode)) {
	t.Helper()

	m.wf.WaitUntilRunning(t, ctx)
	for i := range 2 * m.perMode {
		AddWorkflows(t, m.wf.RegistryN(i))
	}
	var wg sync.WaitGroup
	for _, md := range m.all {
		wg.Go(func() {
			t.Run(md.Name, func(t *testing.T) { fn(t, md) })
		})
	}
	wg.Wait()
}

// Mode is the daprds of one mode: the preview off or on.
type Mode struct {
	Name   string
	Staged bool
	WF     *workflow.Workflow
	// first is the index in WF of the mode's first daprd.
	first int
}

// Idx returns the index in WF of the mode's i-th daprd.
func (m Mode) Idx(i int) int {
	return m.first + i
}

// Mgmt returns a management client of the mode's i-th daprd.
func (m Mode) Mgmt(t *testing.T, ctx context.Context, i int) *client.TaskHubGrpcClient {
	t.Helper()
	return m.WF.ManagementClientN(t, ctx, m.Idx(i))
}

// Connect connects a worker to the mode's i-th daprd and waits until it is
// connected.
func (m Mode) Connect(t *testing.T, ctx context.Context, i int) *workflow.ConnectedWorker {
	t.Helper()
	worker := m.WF.ConnectWorkerN(t, ctx, m.Idx(i), m.WF.RegistryN(m.Idx(i)))
	m.WF.WaitForConnectedWorkersN(t, ctx, m.Idx(i), 1)
	return worker
}

// Call runs op as the package function Call does, for the mode.
func (m Mode) Call(ctx context.Context, op func(context.Context) error) Outcome {
	return Call(ctx, m.Staged, op)
}

// WaitNoWorker waits until the mode's i-th daprd has no worker and, with the
// preview on, hosts the workflow actor type as a fallback host or, with it
// off, no longer hosts it.
func (m Mode) WaitNoWorker(t *testing.T, ctx context.Context, i int) {
	t.Helper()

	m.WF.WaitForNoConnectedWorkersN(t, ctx, m.Idx(i))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, m.Staged, m.WF.HostsActorType(c, ctx, m.Idx(i), m.WF.WorkflowActorType(m.Idx(i))))
	}, time.Second*20, time.Millisecond*50)
}

// StartWith connects a worker to the mode's i-th daprd, starts each of ids
// as name and waits until each has the status exp, then disconnects the
// worker and waits until the daprd has none.
func (m Mode) StartWith(t *testing.T, ctx context.Context, i int, name, exp string, ids ...api.InstanceID) {
	t.Helper()

	worker := m.Connect(t, ctx, i)
	mgmt := m.Mgmt(t, ctx, i)
	for _, id := range ids {
		_, err := mgmt.ScheduleNewWorkflow(ctx, name, api.WithInstanceID(id))
		require.NoError(t, err)
		WaitStatus(t, ctx, mgmt, id, exp)
	}
	worker.Disconnect(t)
	m.WaitNoWorker(t, ctx, i)
}

// holder returns the index in the mode of the first of its first n daprds
// that holds a workflow actor, or -1 when none does.
func (m Mode) holder(c assert.TestingT, ctx context.Context, n int) int {
	for i := range n {
		if cnt, _ := m.WF.DaprN(m.Idx(i)).ActiveActorCount(c, ctx, m.WF.WorkflowActorType(m.Idx(i))); cnt > 0 {
			return i
		}
	}
	return -1
}

// PurgeThroughNonOwner runs on two daprds of one app. It starts id on the
// first daprd and leaves it RUNNING with no worker on either. With the
// preview on, it then loads the workflow actor of id with a
// raise of an event the workflow does not wait for. It force purges id
// through the daprd that does not hold the actor, checks that id is gone,
// and returns that daprd's index and the management clients of both.
func (m Mode) PurgeThroughNonOwner(t *testing.T, ctx context.Context, id api.InstanceID) (int, []*client.TaskHubGrpcClient) {
	t.Helper()

	m.StartWith(t, ctx, 0, WfEvent, StatusRunning, id)
	m.WaitNoWorker(t, ctx, 1)
	mgmt := []*client.TaskHubGrpcClient{m.Mgmt(t, ctx, 0), m.Mgmt(t, ctx, 1)}

	raise := func(ctx context.Context) error { return mgmt[0].RaiseEvent(ctx, id, "other") }
	assert.Equal(t, Want(m.Staged, NoWorker, Accepted), m.Call(ctx, raise))

	// With the preview off, no daprd holds the actor. With it on, the raise
	// loaded it on its owner, unless the daprd that handled the raise had
	// not yet applied the table that places the type on both daprds: it
	// then activated the actor on itself, the table's update halted it as
	// not placed there, and nothing loads it again before the next raise.
	purger := 1
	if m.Staged {
		owner := -1
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			if owner = m.holder(c, ctx, 2); owner < 0 {
				assert.Equal(c, Accepted, m.Call(ctx, raise))
				assert.Fail(c, "no daprd holds the actor")
			}
		}, time.Second*10, time.Millisecond*500)
		purger = 1 - owner
	}

	got := m.Call(ctx, func(ctx context.Context) error {
		return mgmt[purger].PurgeWorkflowState(ctx, id, api.WithForcePurge(true))
	})
	assert.Equal(t, Accepted, got)
	assert.Equal(t, StatusNotFound, StatusOf(ctx, mgmt[purger], id))
	return purger, mgmt
}

// StatusOf returns the runtime status of id, StatusNotFound if it does not
// exist, or the error of the read.
func StatusOf(ctx context.Context, mgmt *client.TaskHubGrpcClient, id api.InstanceID, opts ...api.FetchWorkflowMetadataOptions) string {
	fctx, cancel := context.WithTimeout(ctx, OpTimeout)
	defer cancel()
	meta, err := mgmt.FetchWorkflowMetadata(fctx, id, opts...)
	if errors.Is(err, api.ErrInstanceNotFound) {
		return StatusNotFound
	}
	if err != nil {
		return "error: " + err.Error()
	}
	return strings.TrimPrefix(meta.GetRuntimeStatus().String(), "ORCHESTRATION_STATUS_")
}

// WaitStatus waits until id has the runtime status exp.
func WaitStatus(t *testing.T, ctx context.Context, mgmt *client.TaskHubGrpcClient, id api.InstanceID, exp string, opts ...api.FetchWorkflowMetadataOptions) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, exp, StatusOf(ctx, mgmt, id, opts...))
	}, time.Second*30, time.Millisecond*100, id)
}

// TimerDue returns when the first timer of id comes due: the FireAt of its
// TimerCreated event, which daprd gives the timer's reminder as its due time.
func TimerDue(t *testing.T, ctx context.Context, mgmt *client.TaskHubGrpcClient, id api.InstanceID) time.Time {
	t.Helper()

	for _, e := range history(t, ctx, mgmt, id) {
		if tc := e.GetTimerCreated(); tc != nil {
			return tc.GetFireAt().AsTime()
		}
	}
	require.Fail(t, "no TimerCreated event in the history", id)
	return time.Time{}
}

// CompletedAt returns the time of the ExecutionCompleted event of id. daprd
// makes the retention reminder of a completed instance due one retention
// period after it.
func CompletedAt(t *testing.T, ctx context.Context, mgmt *client.TaskHubGrpcClient, id api.InstanceID) time.Time {
	t.Helper()

	for _, e := range history(t, ctx, mgmt, id) {
		if e.GetExecutionCompleted() != nil {
			return e.GetTimestamp().AsTime()
		}
	}
	require.Fail(t, "no ExecutionCompleted event in the history", id)
	return time.Time{}
}

func history(t *testing.T, ctx context.Context, mgmt *client.TaskHubGrpcClient, id api.InstanceID) []*protos.HistoryEvent {
	t.Helper()

	hctx, cancel := context.WithTimeout(ctx, OpTimeout)
	defer cancel()
	hist, err := mgmt.GetInstanceHistory(hctx, id)
	require.NoError(t, err)
	return hist.GetEvents()
}

// Workflow names of AddWorkflows.
const (
	// WfDone completes at once.
	WfDone = "done"
	// WfEvent waits for the event EvGo and returns its payload.
	WfEvent = "event"
	// WfActivity calls the activity ActQuick and completes.
	WfActivity = "activity"
	// WfParent calls WfDone as a child workflow with the instance ID of the
	// parent plus "-child".
	WfParent = "parent"

	EvGo     = "go"
	ActQuick = "quick"
)

// AddWorkflows adds the workflows the cases share to r.
func AddWorkflows(t *testing.T, r *task.TaskRegistry) {
	t.Helper()

	require.NoError(t, r.AddWorkflowN(WfDone, func(*task.WorkflowContext) (any, error) {
		return workflow.DoneOutput, nil
	}))
	require.NoError(t, r.AddWorkflowN(WfEvent, func(ctx *task.WorkflowContext) (any, error) {
		var payload string
		if err := ctx.WaitForSingleEvent(EvGo, time.Hour).Await(&payload); err != nil {
			return nil, err
		}
		return payload, nil
	}))
	require.NoError(t, r.AddWorkflowN(WfActivity, func(ctx *task.WorkflowContext) (any, error) {
		return workflow.DoneOutput, ctx.CallActivity(ActQuick).Await(nil)
	}))
	require.NoError(t, r.AddWorkflowN(WfParent, func(ctx *task.WorkflowContext) (any, error) {
		return workflow.DoneOutput, ctx.CallChildWorkflow(WfDone,
			task.WithChildWorkflowInstanceID(string(ctx.ID)+"-child"),
		).Await(nil)
	}))
	require.NoError(t, r.AddActivityN(ActQuick, func(task.ActivityContext) (any, error) {
		return nil, nil
	}))
}
