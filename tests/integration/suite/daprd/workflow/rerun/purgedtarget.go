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

package rerun

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(purgedtarget))
}

// Two reruns into the same instance ID, the first purged in between, each run
// the activities their workflow code schedules. The SDK derives an activity's
// TaskExecutionId from the instance and execution IDs, and daprd recognises a
// repeated dispatch by it, so if both reruns kept their source's execution ID
// the second rerun's activity would follow the first one's finished call
// instead of running, and the second rerun would never complete. The
// reruns start from a timer, so the activity is scheduled by the rerun's
// workflow code rather than copied from the source's history.
type purgedtarget struct {
	workflow *workflow.Workflow
}

func (p *purgedtarget) Setup(t *testing.T) []framework.Option {
	p.workflow = workflow.New(t)

	return []framework.Option{
		framework.WithProcesses(p.workflow),
	}
}

func (p *purgedtarget) Run(t *testing.T, ctx context.Context) {
	p.workflow.WaitUntilRunning(t, ctx)

	var (
		lock     sync.Mutex
		notified []string
	)
	p.workflow.Registry().AddWorkflowN("foo", func(ctx *task.WorkflowContext) (any, error) {
		if err := ctx.CreateTimer(time.Millisecond).Await(nil); err != nil {
			return nil, err
		}
		return nil, ctx.CallActivity("notify").Await(nil)
	})
	p.workflow.Registry().AddActivityN("notify", func(ctx task.ActivityContext) (any, error) {
		lock.Lock()
		defer lock.Unlock()
		notified = append(notified, ctx.GetTaskExecutionID())
		return nil, nil
	})

	client := p.workflow.BackendClient(t, ctx)

	id, err := client.ScheduleNewWorkflow(ctx, "foo", api.WithInstanceID("source"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)

	rerun := func(msg string) {
		t.Helper()
		newID, err := client.RerunWorkflowFromEvent(ctx, id, 0, api.WithRerunNewInstanceID("target"))
		require.NoError(t, err)
		_, err = client.WaitForWorkflowCompletion(ctx, newID)
		require.NoError(t, err, msg)
	}

	rerun("the first rerun did not complete")
	require.NoError(t, client.PurgeWorkflowState(ctx, "target"))
	rerun("the second rerun did not complete: its activity followed the first rerun's finished call instead of running")

	lock.Lock()
	defer lock.Unlock()
	require.Len(t, notified, 3, "each rerun's activity runs once, after the source's: %v", notified)
	assert.NotEqual(t, notified[1], notified[2], "two reruns into the same instance ID dispatched the same TaskExecutionId")
}
