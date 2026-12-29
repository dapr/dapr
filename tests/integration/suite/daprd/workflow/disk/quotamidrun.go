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

package disk

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(quotamidrun))
}

type quotamidrun struct {
	wf      *workflow.Workflow
	firedCh chan struct{}
}

func (m *quotamidrun) Setup(t *testing.T) []framework.Option {
	m.firedCh = make(chan struct{}, 10)
	m.wf = workflow.New(t,
		workflow.WithSchedulerOptions(scheduler.WithEtcdSpaceQuota("16Mi")),
		workflow.WithAddOrchestrator(t, "multiTimerFlow", func(ctx *task.WorkflowContext) (any, error) {
			// Healthz flips only when a scheduler job fires after the quota
			// is used up and the scheduler's own write for it is refused.
			// Every turn here is a timer firing that creates the next timer,
			// so wherever the quota-hit instant falls, either that create is
			// refused (the timer's trigger fails, and recording the failed
			// attempt is a refused write) or the next timer is already armed
			// and fails the same way when it fires. No activities: an
			// activity's result wakes the workflow through a reminder that
			// daprd retries for as long as the quota is full, holding the
			// activity's trigger open with no timer armed, so a quota hit in
			// that window leaves nothing to fire and healthz at 200.
			// Enough iterations that the workflow outlives a slow fill.
			for range 300 {
				if err := ctx.CreateTimer(time.Second).Await(nil); err != nil {
					return nil, err
				}
				select {
				case m.firedCh <- struct{}{}:
				default:
				}
			}
			return nil, nil
		}),
	)
	return []framework.Option{framework.WithProcesses(m.wf)}
}

func (m *quotamidrun) Run(t *testing.T, ctx context.Context) {
	m.wf.WaitUntilRunning(t, ctx)

	sched := m.wf.Scheduler()
	cl := m.wf.BackendClient(t, ctx)

	id, err := cl.ScheduleNewWorkflow(ctx, "multiTimerFlow",
		api.WithInstanceID("wf-quotamidrun"))
	require.NoError(t, err)

	firedCtx, cancelFired := context.WithTimeout(ctx, 10*time.Second)
	defer cancelFired()
	select {
	case <-m.firedCh:
	case <-firedCtx.Done():
		t.Fatalf("workflow did not progress past its first timer: %v", firedCtx.Err())
	}

	sched.FillQuota(t, ctx, "quota-mid/")

	// The healthz assertion is not made under WorkflowsFastPath, where daprd
	// drives some wake-ups locally instead of through scheduler jobs; the
	// argument above has not been checked in that mode. The kill below still
	// applies in both modes: timers remain durable scheduler jobs, so the
	// workflow cannot progress past its next timer once the scheduler is gone.
	if !m.wf.FastPath() {
		httpClient := client.HTTP(t)
		healthzURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", sched.HealthzPort())
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthzURL, nil)
			if !assert.NoError(c, err) {
				return
			}
			resp, err := httpClient.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			if err != nil {
				return
			}
			assert.NotEqual(c, http.StatusOK, resp.StatusCode)
		}, 15*time.Second, 50*time.Millisecond)
	}

	sched.Kill(t)

	waitCtx, cancelWait := context.WithTimeout(ctx, 3*time.Second)
	defer cancelWait()
	_, waitErr := cl.WaitForWorkflowCompletion(waitCtx, id)
	require.Error(t, waitErr, "workflow must not complete while scheduler is dead")
}
