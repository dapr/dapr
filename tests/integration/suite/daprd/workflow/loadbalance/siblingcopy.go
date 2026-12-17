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

package loadbalance

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(siblingcopy))
}

// siblingcopy parks an activity result on its executor actor before the
// waiter's watch stream opens, as when the result reaches the key's owner
// first. With no waiter and no watch stream there, the executor actor also
// forwards a copy to the task's key in the format of daprds from before the
// activity key change, which wait on that key during a rolling upgrade. No
// such daprd runs here, so nothing takes the copy. Once the workflow
// completed, every executor actor must go idle: the copy must not keep its
// actor active.
type siblingcopy struct {
	workflow *workflow.Workflow
	gate     string
}

func (s *siblingcopy) Setup(t *testing.T) []framework.Option {
	s.gate = filepath.Join(t.TempDir(), "open")
	s.workflow = workflow.New(t,
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(exec.WithEnvVars(t,
			"DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK", "1000000",
			"DAPR_WORKFLOW_TEST_ACTIVITY_WATCH_GATE", s.gate,
			"DAPR_WORKFLOW_TEST_SIBLING_PARK_WINDOW", "1s",
		))),
	)

	return []framework.Option{
		framework.WithProcesses(s.workflow),
	}
}

func (s *siblingcopy) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)

	reg := s.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("siblingcopy", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallActivity("act").Await(nil)
	}))
	require.NoError(t, reg.AddActivityN("act", func(task.ActivityContext) (any, error) {
		return nil, nil
	}))
	cl := s.workflow.BackendClient(t, ctx)

	id, err := cl.ScheduleNewWorkflow(ctx, "siblingcopy", api.WithInstanceID("siblingcopy"))
	require.NoError(t, err)

	// The result and its copy park on two executor actors: the task's and
	// the one of its key in the other format.
	executorType := s.workflow.ExecutorActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := s.workflow.Dapr().ActiveActorCount(c, ctx, executorType)
		assert.Equal(c, 2, n)
	}, time.Second*10, time.Millisecond*10)

	require.NoError(t, os.WriteFile(s.gate, nil, 0o600))
	_, err = cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := s.workflow.Dapr().ActiveActorCount(c, ctx, executorType)
		assert.Zero(c, n, "an executor actor still holds a copy that nothing takes")
	}, time.Second*5, time.Millisecond*10)
}
