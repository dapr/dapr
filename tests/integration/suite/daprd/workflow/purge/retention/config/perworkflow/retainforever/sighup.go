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

package retainforever

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/log"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(sighup))
}

const (
	retainForeverSighupBefore = `
apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: wfsighup
spec:
  workflow:
    stateRetentionPolicy:
      completed: "1s"
`
	retainForeverSighupAfter = retainForeverSighupBefore + `      workflows:
        - name: keep
          retainForever: true
`
)

// sighup: a SIGHUP reload that adds a retainForever entry
// exempts instances that complete afterwards.
type sighup struct {
	workflow   *workflow.Workflow
	configFile string
	log        *log.Log
}

func (r *sighup) Setup(t *testing.T) []framework.Option {
	r.configFile = os.WriteFileYaml(t, retainForeverSighupBefore)
	r.log = log.New()
	r.workflow = workflow.New(t, workflow.WithDaprdOptions(0,
		daprd.WithConfigs(r.configFile),
		daprd.WithExecOptions(exec.WithStdout(r.log), exec.WithStderr(r.log)),
	))
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *sighup) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	reg := r.workflow.Registry()
	for _, name := range []string{"keep", "other"} {
		require.NoError(t, reg.AddWorkflowN(name, func(*task.WorkflowContext) (any, error) {
			return nil, nil
		}))
	}
	cl := r.workflow.BackendClient(t, ctx)
	rows := fworkflow.InstanceRowCounter(t, ctx, r.workflow)

	before, err := cl.ScheduleNewWorkflow(ctx, "keep")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, before)
	require.NoError(t, err)
	fworkflow.WaitPurged(t, rows, string(before), "app-wide TTL did not purge before the entry existed")

	os.WriteFileTo(t, r.configFile, retainForeverSighupAfter)
	r.log.Reset()
	r.workflow.Dapr().SignalHUP(t)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, r.log.Contains("dapr initialized. Status: Running"))
	}, time.Second*20, time.Millisecond*10)
	r.workflow.WaitUntilRunning(t, ctx)
	cl = r.workflow.BackendClient(t, ctx)

	after, err := cl.ScheduleNewWorkflow(ctx, "keep")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, after)
	require.NoError(t, err)
	other, err := cl.ScheduleNewWorkflow(ctx, "other")
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, other)
	require.NoError(t, err)

	fworkflow.WaitPurged(t, rows, string(other), "app-wide TTL did not purge other after the reload")
	assert.Positive(t, rows(t, string(after)), "the reloaded retainForever entry did not keep the workflow")
}
