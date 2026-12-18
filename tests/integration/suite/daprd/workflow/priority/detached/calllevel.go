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

package detached

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1 "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(calllevel))
}

// calllevel checks a detached workflow scheduled with a level runs at it, and
// the caller's history and the detached workflow's start keep it.
type calllevel struct {
	workflow *workflow.Workflow
}

func (c *calllevel) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t,
		workflow.WithFastPath(false),
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: priority
spec:
  workflow:
    maxConcurrentWorkflowInvocations: 10
    maxConcurrentActivityInvocations: 10
    activityDispatchMode: pull
    priority:
      default:
        priorityLevel: high
        fairnessWeight: 2
      workflows:
        - name: parent
          priorityLevel: critical
          fairnessWeight: 6
`)),
	)

	return []framework.Option{
		framework.WithProcesses(c.workflow),
	}
}

func (c *calllevel) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)
	low := protos.PriorityLevel_PRIORITY_LEVEL_LOW

	release := make(chan struct{})
	registry := c.workflow.Registry()
	require.NoError(t, registry.AddActivityN("act", func(ctx task.ActivityContext) (any, error) {
		select {
		case <-release:
		case <-ctx.Context().Done():
		}
		return nil, nil
	}))
	require.NoError(t, registry.AddWorkflowN("detached", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallActivity("act").Await(nil)
	}))
	require.NoError(t, registry.AddWorkflowN("parent", func(ctx *task.WorkflowContext) (any, error) {
		_, err := ctx.ScheduleNewDetachedWorkflow("detached",
			task.WithDetachedWorkflowInstanceID("detached"),
			task.WithDetachedWorkflowPriority(low))
		return nil, err
	}))

	client := c.workflow.BackendClient(t, ctx)
	id, err := client.ScheduleNewWorkflow(ctx, "parent")
	require.NoError(t, err)

	sched := c.workflow.SchedulerClientN(t, ctx, 0)
	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		jobs, listErr := c.workflow.ListActivityReminders(ctx, sched, 0)
		if assert.NoError(col, listErr) && assert.Len(col, jobs, 1) {
			meta := jobs[0].GetMetadata()
			// The call's low, not the caller's critical, with the default's weight 2.
			assert.Equal(col, schedulerv1.PriorityLevel_PRIORITY_LEVEL_LOW, meta.GetPriority().GetLevel())
			assert.Equal(col, uint32(2), meta.GetPriority().GetFairnessWeight())
		}
	}, time.Second*10, time.Millisecond*10)

	close(release)
	for _, iid := range []api.InstanceID{id, "detached"} {
		meta, waitErr := client.WaitForWorkflowCompletion(ctx, iid)
		require.NoError(t, waitErr)
		assert.True(t, api.WorkflowMetadataIsComplete(meta), string(iid))
	}

	hist, err := client.GetInstanceHistory(ctx, id)
	require.NoError(t, err)
	var created *protos.DetachedWorkflowInstanceCreatedEvent
	for _, e := range hist.GetEvents() {
		if dw := e.GetDetachedWorkflowInstanceCreated(); dw != nil {
			created = dw
		}
	}
	require.NotNil(t, created)
	assert.Equal(t, low, created.GetPriority().GetPriorityLevel(), "the caller's history keeps the call's level")

	hist, err = client.GetInstanceHistory(ctx, "detached")
	require.NoError(t, err)
	var started *protos.ExecutionStartedEvent
	for _, e := range hist.GetEvents() {
		if es := e.GetExecutionStarted(); es != nil {
			started = es
		}
	}
	require.NotNil(t, started)
	assert.Equal(t, low, started.GetPriority().GetPriorityLevel(), "the detached workflow starts at the call's level")
}
