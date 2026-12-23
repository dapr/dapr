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
	suite.Register(new(fastpath))
}

type fastpath struct {
	workflow *workflow.Workflow
}

func (f *fastpath) Setup(t *testing.T) []framework.Option {
	// The feature goes through WithFeatureEnabled so it joins the harness's
	// feature list for the leg (daprd keeps only the last spec.features it
	// loads); the manifest carries only the non-feature setting.
	configManifest := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: globalmax
spec:
  workflow:
    globalMaxConcurrentWorkflowInvocations: 2
`
	const appID = "globalmax-fastpath"
	perDaprd := []daprd.Option{
		daprd.WithConfigManifests(t, configManifest),
		daprd.WithFeatureEnabled(t, "WorkflowsFastPath"),
		daprd.WithAppID(appID),
	}
	f.workflow = workflow.New(t,
		workflow.WithDaprds(3),
		workflow.WithDaprdOptions(0, perDaprd...),
		workflow.WithDaprdOptions(1, perDaprd...),
		workflow.WithDaprdOptions(2, perDaprd...),
	)

	return []framework.Option{
		framework.WithProcesses(f.workflow),
	}
}

func (f *fastpath) Run(t *testing.T, ctx context.Context) {
	f.workflow.WaitUntilRunning(t, ctx)

	in := inside.New()
	defer in.ReleaseAll()

	for idx := range 3 {
		f.workflow.RegistryN(idx).AddWorkflowN("globalmax", func(ctx *task.WorkflowContext) (any, error) {
			in.Enter(string(ctx.ID))
			return nil, nil
		})
	}

	clients := f.workflow.BackendClients(t, ctx)

	for _, cl := range clients {
		_, err := cl.ScheduleNewWorkflow(ctx, "globalmax", api.WithStartTime(time.Now()))
		require.NoError(t, err)
	}

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 2, in.Count())
	}, time.Second*10, time.Millisecond*10)

	time.Sleep(time.Second * 2)
	assert.Equal(t, 2, in.Count(), "the concurrency cap must hold with WorkflowsFastPath enabled")

	in.ReleaseOne(t)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 3, in.Count())
	}, time.Second*10, time.Millisecond*10)
}
