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
	suite.Register(new(instance))
}

// instance tests that globalMaxConcurrentWorkflowInvocations is enforced
// across multiple daprd replicas sharing the same scheduler. Uses 3 replicas
// to prove the limit isn't just an artifact of having 2 daprds.
type instance struct {
	workflow *workflow.Workflow
}

func (i *instance) Setup(t *testing.T) []framework.Option {
	configManifest := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: globalmax
spec:
  workflow:
    globalMaxConcurrentWorkflowInvocations: 2
`
	const appID = "globalmax-instance"
	i.workflow = workflow.New(t,
		workflow.WithDaprds(3),
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, configManifest), daprd.WithAppID(appID)),
		workflow.WithDaprdOptions(1, daprd.WithConfigManifests(t, configManifest), daprd.WithAppID(appID)),
		workflow.WithDaprdOptions(2, daprd.WithConfigManifests(t, configManifest), daprd.WithAppID(appID)),
	)

	return []framework.Option{
		framework.WithProcesses(i.workflow),
	}
}

func (i *instance) Run(t *testing.T, ctx context.Context) {
	i.workflow.WaitUntilRunning(t, ctx)

	in := inside.New()
	defer in.ReleaseAll()

	for idx := range 3 {
		i.workflow.RegistryN(idx).AddWorkflowN("globalmax", func(ctx *task.WorkflowContext) (any, error) {
			in.Enter(string(ctx.ID))
			return nil, nil
		})
	}

	clients := i.workflow.BackendClients(t, ctx)

	// Schedule 3 workflows across 3 instances - only 2 should run (the limit).
	for _, cl := range clients {
		_, err := cl.ScheduleNewWorkflow(ctx, "globalmax", api.WithStartTime(time.Now()))
		require.NoError(t, err)
	}

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 2, in.Count())
	}, time.Second*10, time.Millisecond*10)

	// 3rd should be held back.
	time.Sleep(time.Second * 2)
	assert.Equal(t, 2, in.Count())

	// Release one, verify 3rd starts.
	in.ReleaseOne(t)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 3, in.Count())
	}, time.Second*10, time.Millisecond*10)
}
