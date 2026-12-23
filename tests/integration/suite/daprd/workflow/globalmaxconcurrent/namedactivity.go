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

package globalmaxconcurrent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/framework/workflow/inside"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(namedactivity))
}

// namedactivity tests per-activity-name concurrency limits across multiple
// daprd replicas. Activity "slow" is limited to 1 concurrent, while "fast"
// has no per-name limit and should run freely.
type namedactivity struct {
	workflow *workflow.Workflow
}

func (n *namedactivity) Setup(t *testing.T) []framework.Option {
	configManifest := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: namedlimits
spec:
  workflow:
    activityConcurrencyLimits:
      - name: slow
        maxConcurrent: 1
`
	const appID = "globalmax-namedactivity"
	n.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, configManifest), daprd.WithAppID(appID)),
		workflow.WithDaprdOptions(1, daprd.WithConfigManifests(t, configManifest), daprd.WithAppID(appID)),
	)

	return []framework.Option{
		framework.WithProcesses(n.workflow),
	}
}

func (n *namedactivity) Run(t *testing.T, ctx context.Context) {
	n.workflow.WaitUntilRunning(t, ctx)

	slow := inside.New()
	fast := inside.New()
	defer slow.ReleaseAll()
	defer fast.ReleaseAll()

	for i := range 2 {
		n.workflow.RegistryN(i).AddWorkflowN("named", func(ctx *task.WorkflowContext) (any, error) {
			s1 := ctx.CallActivity("slow", task.WithActivityInput(inside.ActivityKey(ctx, 1)))
			s2 := ctx.CallActivity("slow", task.WithActivityInput(inside.ActivityKey(ctx, 2)))
			f1 := ctx.CallActivity("fast", task.WithActivityInput(inside.ActivityKey(ctx, 3)))
			f2 := ctx.CallActivity("fast", task.WithActivityInput(inside.ActivityKey(ctx, 4)))
			require.NoError(t, s1.Await(nil))
			require.NoError(t, s2.Await(nil))
			require.NoError(t, f1.Await(nil))
			require.NoError(t, f2.Await(nil))
			return nil, nil
		})
		n.workflow.RegistryN(i).AddActivityN("slow", slow.Activity())
		n.workflow.RegistryN(i).AddActivityN("fast", fast.Activity())
	}

	clients := n.workflow.BackendClients(t, ctx)

	for _, cl := range clients {
		_, err := cl.ScheduleNewWorkflow(ctx, "named", api.WithStartTime(time.Now()))
		require.NoError(t, err)
	}

	// "fast" has no per-name limit, so all 4 fast activities should start.
	// "fast" has no per-name limit so all 4 should start.
	// "slow" is limited to 1 concurrent so only 1 should be running.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 4, fast.Count())
		assert.Equal(c, 1, slow.Count())
	}, time.Second*10, time.Millisecond*10)

	time.Sleep(time.Second * 2)
	assert.Equal(t, 1, slow.Count())

	// Release the one slow activity, verify the next starts.
	slow.ReleaseOne(t)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 2, slow.Count())
	}, time.Second*10, time.Millisecond*10)

	time.Sleep(time.Second * 2)
	assert.Equal(t, 2, slow.Count())
}
