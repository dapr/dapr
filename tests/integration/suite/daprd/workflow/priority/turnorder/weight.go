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

package turnorder

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(weight))
}

// weight checks turns of one level waiting for the sidecar's one workflow
// slot are shared between workflow names in proportion to fairness weight.
type weight struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
}

func (w *weight) Setup(t *testing.T) []framework.Option {
	w.logline = logline.New(t, logline.WithCaptureAll())
	w.workflow = workflow.New(t,
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(
			exec.WithStdout(w.logline.Stdout()),
			exec.WithStderr(w.logline.Stderr()),
		), daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: turnorderweight
spec:
  workflow:
    maxConcurrentWorkflowInvocations: 1
    priority:
      workflows:
        - name: heavy
          fairnessWeight: 3
        - name: light
          fairnessWeight: 1
`)),
	)

	return []framework.Option{
		framework.WithProcesses(w.logline, w.workflow),
	}
}

func (w *weight) Run(t *testing.T, ctx context.Context) {
	w.workflow.WaitUntilRunning(t, ctx)

	var (
		lock    sync.Mutex
		order   []string
		holding = make(chan struct{})
		release = make(chan struct{})
	)
	// A failed wait below must not leave hold blocked through teardown.
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	registry := w.workflow.Registry()
	// hold takes the one workflow slot until released.
	require.NoError(t, registry.AddWorkflowN("hold", func(ctx *task.WorkflowContext) (any, error) {
		if !ctx.IsReplaying {
			close(holding)
			<-release
		}
		return nil, nil
	}))
	for _, name := range []string{"heavy", "light"} {
		require.NoError(t, registry.AddWorkflowN(name, func(ctx *task.WorkflowContext) (any, error) {
			if !ctx.IsReplaying {
				lock.Lock()
				order = append(order, name)
				lock.Unlock()
			}
			return nil, nil
		}))
	}

	client := w.workflow.BackendClient(t, ctx)
	errCh := make(chan error, 7)
	start := func(name string, i int) api.InstanceID {
		id := api.InstanceID(fmt.Sprintf("%s-%d", name, i))
		go func() {
			_, err := client.ScheduleNewWorkflow(ctx, name, api.WithInstanceID(id))
			errCh <- err
		}()
		return id
	}

	hold := start("hold", 0)
	select {
	case <-holding:
	case <-time.After(time.Second * 10):
		require.Fail(t, "hold did not start")
	}

	ids := make([]api.InstanceID, 0, 6)
	for i := range 3 {
		ids = append(ids, start("light", i), start("heavy", i))
	}
	waitQueued(t, w.logline, ids...)
	lock.Lock()
	assert.Empty(t, order, "nothing runs while hold has the slot")
	lock.Unlock()

	releaseOnce()
	for range 7 {
		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-ctx.Done():
			require.Fail(t, "a workflow start did not return")
		}
	}
	for _, id := range append(ids, hold) {
		meta, err := client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		assert.True(t, api.WorkflowMetadataIsComplete(meta), string(id))
	}

	lock.Lock()
	defer lock.Unlock()
	// heavy is charged a third of light per turn, so it gets three of the
	// first four turns whichever name arrived first.
	require.Len(t, order, 6)
	heavy := 0
	for _, name := range order[:4] {
		if name == "heavy" {
			heavy++
		}
	}
	assert.Equal(t, 3, heavy, "%v", order)
}
