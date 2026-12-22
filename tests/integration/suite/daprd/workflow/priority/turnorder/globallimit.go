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
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(globallimit))
}

// globallimit checks turns held by globalMaxConcurrentWorkflowInvocations run
// in arrival order, whatever their priority level. They wait at the scheduler,
// not on the sidecar.
type globallimit struct {
	workflow *workflow.Workflow
}

func (l *globallimit) Setup(t *testing.T) []framework.Option {
	l.workflow = workflow.New(t,
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: turnordergloballimit
spec:
  workflow:
    globalMaxConcurrentWorkflowInvocations: 1
    priority:
      workflows:
        - name: critical
          priorityLevel: critical
        - name: low
          priorityLevel: low
`)),
	)

	return []framework.Option{
		framework.WithProcesses(l.workflow),
	}
}

func (l *globallimit) Run(t *testing.T, ctx context.Context) {
	l.workflow.WaitUntilRunning(t, ctx)

	var (
		lock    sync.Mutex
		order   []string
		holding = make(chan struct{})
		release = make(chan struct{})
	)
	registry := l.workflow.Registry()
	// hold takes the one global workflow slot until released.
	require.NoError(t, registry.AddWorkflowN("hold", func(ctx *task.WorkflowContext) (any, error) {
		if !ctx.IsReplaying {
			close(holding)
			<-release
		}
		return nil, nil
	}))
	for _, name := range []string{"critical", "low", "normal"} {
		require.NoError(t, registry.AddWorkflowN(name, func(ctx *task.WorkflowContext) (any, error) {
			if !ctx.IsReplaying {
				lock.Lock()
				order = append(order, name)
				lock.Unlock()
			}
			return nil, nil
		}))
	}

	client := l.workflow.BackendClient(t, ctx)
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

	// Started apart so the scheduler sees them in this order.
	ids := make([]api.InstanceID, 0, 6)
	for _, name := range []string{"low", "low", "normal", "normal", "critical", "critical"} {
		ids = append(ids, start(name, len(ids)))
		time.Sleep(time.Millisecond * 300)
	}
	// Nothing signals that every start is waiting for the slot, so give them the time.
	time.Sleep(time.Second * 2)
	lock.Lock()
	assert.Empty(t, order, "nothing runs while hold has the slot")
	lock.Unlock()

	close(release)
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
	assert.Equal(t, []string{"low", "low", "normal", "normal", "critical", "critical"}, order)
}
