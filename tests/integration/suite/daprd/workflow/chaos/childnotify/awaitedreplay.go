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

package childnotify

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/components-contrib/state"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/statestore"
	"github.com/dapr/dapr/tests/integration/framework/process/statestore/fault"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/framework/socket"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(awaitedreplay))
}

// awaitedreplay is parentreplay with a child that completes while an activity
// it started is still running. The parent's replay of the child's creation
// must still be a no-op: refusing it while the activity result is awaited
// fails the parent's turn on every retry until that activity returns.
//
// The refusal only sticks while the completed child stays resident, since the
// awaited-result guard lives in memory. A completed child deactivates once
// its completion reaches the parent, so here the parent's history is slower
// to read than the child's bounded notification, as a large history on a
// loaded store is: every delivery to a parent that has to load its history
// times out, the child keeps retrying it, and stays resident with the guard
// set. A parent that commits the replayed creation keeps its state cached,
// so the delivery then lands without a load.
type awaitedreplay struct {
	workflow *workflow.Workflow
	ss       *statestore.StateStore
	store    *fault.Store
}

// awaitedreplayNotifyTimeout shrinks the child's notification bound below its
// 5s default to keep the run short; awaitedreplayReadDelay is how much longer
// a read of the parent's history takes.
const (
	awaitedreplayNotifyTimeout = 2 * time.Second
	awaitedreplayReadDelay     = 3 * time.Second
)

func (a *awaitedreplay) Setup(t *testing.T) []framework.Option {
	os.SkipWindows(t)

	a.store = fault.New(t)
	sock := socket.New(t)
	a.ss = statestore.New(t,
		statestore.WithSocket(sock),
		statestore.WithStateStore(a.store),
	)

	a.workflow = workflow.New(t,
		workflow.WithMTLS(t),
		workflow.WithNoDB(),
		workflow.WithDaprdOptions(0,
			daprd.WithSocket(t, sock),
			daprd.WithExecOptions(exec.WithEnvVars(t,
				"DAPR_WORKFLOW_TEST_PARENT_NOTIFY_TIMEOUT", awaitedreplayNotifyTimeout.String(),
			)),
			daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mystore
spec:
  type: state.%s
  version: v1
  metadata:
  - name: actorStateStore
    value: "true"
`, a.ss.SocketName())),
		),
	)

	return []framework.Option{
		framework.WithProcesses(a.ss, a.workflow),
	}
}

func (a *awaitedreplay) Run(t *testing.T, ctx context.Context) {
	a.workflow.WaitUntilRunning(t, ctx)

	const parentID = "awaitedreplay-p"
	const childID = "awaitedreplay-c"

	var runs, slowRuns atomic.Int32
	releaseCh := make(chan struct{})
	slowCh := make(chan struct{})
	t.Cleanup(func() { close(slowCh) })
	reg := a.workflow.Registry()
	require.NoError(t, reg.AddActivityN("once", func(actx task.ActivityContext) (any, error) {
		runs.Add(1)
		select {
		case <-releaseCh:
			return nil, nil
		case <-actx.Context().Done():
			return nil, actx.Context().Err()
		}
	}))
	// Started by the child and never awaited: it returns only after the
	// parent has completed, so the child's result for it stays awaited for
	// the whole test.
	require.NoError(t, reg.AddActivityN("slow", func(actx task.ActivityContext) (any, error) {
		slowRuns.Add(1)
		select {
		case <-slowCh:
			return nil, nil
		case <-actx.Context().Done():
			return nil, actx.Context().Err()
		}
	}))
	require.NoError(t, reg.AddWorkflowN("child", func(ctx *task.WorkflowContext) (any, error) {
		if err := ctx.CallActivity("once").Await(nil); err != nil {
			return nil, err
		}
		// Started in the turn that completes the child, after its last
		// awaited result: any result arriving clears the guard.
		ctx.CallActivity("slow")
		return "replayed", nil
	}))
	require.NoError(t, reg.AddActivityN("noop", func(task.ActivityContext) (any, error) {
		return nil, nil
	}))
	require.NoError(t, reg.AddWorkflowN("parent", func(ctx *task.WorkflowContext) (any, error) {
		if err := ctx.CallActivity("noop").Await(nil); err != nil {
			return nil, err
		}
		var out string
		if err := ctx.CallChildWorkflow("child", task.WithChildWorkflowInstanceID(childID)).Await(&out); err != nil {
			return nil, err
		}
		return out, nil
	}))

	// The parent's history reads are slower than the child's notification
	// bound for the whole run.
	a.store.DelayBulkGets(parentID+"||history-", awaitedreplayReadDelay)

	// As in parentreplay: from the child's create on, every parent history
	// save fails, so the parent never commits the creation and replays it.
	var armed, released atomic.Bool
	failed := make(chan struct{})
	completing := make(chan struct{})
	var completingOnce atomic.Bool
	a.store.SetMultiObserver(func(req *state.TransactionalStateRequest) {
		for _, op := range req.Operations {
			if v, ok := op.(state.SetRequest); ok {
				if strings.Contains(v.Key, childID+"||inbox-") && !armed.Load() {
					a.store.ArmFailures(parentID+"||history-", 1<<20, failed)
					armed.Store(true)
				}
				// The save of the child's completing turn, which has already
				// dispatched "slow".
				if released.Load() && strings.Contains(v.Key, childID+"||history-") && completingOnce.CompareAndSwap(false, true) {
					close(completing)
				}
			}
		}
	})

	client := a.workflow.BackendClient(t, ctx)
	_, err := client.ScheduleNewWorkflow(ctx, "parent", api.WithInstanceID(parentID))
	require.NoError(t, err)
	select {
	case <-failed:
	case <-time.After(time.Second * 30):
		require.Fail(t, "the parent's commit of the creation was never attempted")
	}

	require.Eventually(t, func() bool { return runs.Load() == 1 }, time.Second*20, time.Millisecond*10)
	released.Store(true)
	close(releaseCh)
	select {
	case <-completing:
	case <-time.After(time.Second * 20):
		require.Fail(t, "the child's completing turn was never saved")
	}

	// The parent's saves recover. A parent turn that dispatched the creation
	// before the child completed saves within milliseconds of that dispatch,
	// so after this pause every parent save left to come replays the creation
	// against the completed child.
	time.Sleep(time.Second)
	a.store.ArmFailures(parentID+"||history-", 0, nil)

	require.Eventually(t, func() bool { return slowRuns.Load() == 1 }, time.Second*20, time.Millisecond*10)
	child, err := client.FetchWorkflowMetadata(ctx, childID)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_COMPLETED, child.GetRuntimeStatus())

	// The parent replays the creation, with the child's activity result still
	// awaited, commits it, and receives the completion. Refused, the parent
	// retries the creation every few seconds for as long as "slow" runs.
	var output string
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		meta, err := client.FetchWorkflowMetadata(ctx, parentID)
		if assert.NoError(c, err) {
			assert.Equal(c, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus())
			output = meta.GetOutput().GetValue()
		}
	}, time.Second*30, time.Millisecond*100, "the parent must receive the completion while the child awaits an activity result")
	assert.JSONEq(t, `"replayed"`, output)
	assert.Equal(t, int32(1), runs.Load(), "the replayed creation must not run the child again")
	assert.Equal(t, int32(1), slowRuns.Load(), "the child's unawaited activity must run once")
}
