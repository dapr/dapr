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

package callvalue

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(history))
}

// history checks the call's level is kept on the TaskScheduled and
// ChildWorkflowInstanceCreated events, and is the level the child starts
// with. A call without a level leaves all three unset.
type history struct {
	workflow *workflow.Workflow
}

func (h *history) Setup(t *testing.T) []framework.Option {
	h.workflow = workflow.New(t,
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
`)),
	)

	return []framework.Option{
		framework.WithProcesses(h.workflow),
	}
}

func (h *history) Run(t *testing.T, ctx context.Context) {
	h.workflow.WaitUntilRunning(t, ctx)

	registry := h.workflow.Registry()
	require.NoError(t, registry.AddActivityN("act", func(task.ActivityContext) (any, error) {
		return nil, nil
	}))
	require.NoError(t, registry.AddWorkflowN("child", func(*task.WorkflowContext) (any, error) {
		return nil, nil
	}))
	require.NoError(t, registry.AddWorkflowN("parent", func(ctx *task.WorkflowContext) (any, error) {
		tasks := []task.Task{
			ctx.CallActivity("act", task.WithActivityPriority(protos.PriorityLevel_PRIORITY_LEVEL_LOW)),
			ctx.CallActivity("act"),
			ctx.CallChildWorkflow("child",
				task.WithChildWorkflowInstanceID("child-set"),
				task.WithChildWorkflowPriority(protos.PriorityLevel_PRIORITY_LEVEL_BACKGROUND)),
			ctx.CallChildWorkflow("child", task.WithChildWorkflowInstanceID("child-unset")),
		}
		for _, tk := range tasks {
			if err := tk.Await(nil); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}))

	client := h.workflow.BackendClient(t, ctx)
	id, err := client.ScheduleNewWorkflow(ctx, "parent")
	require.NoError(t, err)
	meta, err := client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	require.True(t, api.WorkflowMetadataIsComplete(meta))

	hist, err := client.GetInstanceHistory(ctx, id)
	require.NoError(t, err)
	scheduled := make(map[int32]*protos.Priority)
	created := make(map[string]*protos.Priority)
	for _, e := range hist.GetEvents() {
		if ts := e.GetTaskScheduled(); ts != nil {
			scheduled[e.GetEventId()] = ts.GetPriority()
		}
		if cc := e.GetChildWorkflowInstanceCreated(); cc != nil {
			created[cc.GetInstanceId()] = cc.GetPriority()
		}
	}
	require.Len(t, scheduled, 2)
	assert.Equal(t, protos.PriorityLevel_PRIORITY_LEVEL_LOW, scheduled[0].GetPriorityLevel())
	assert.Nil(t, scheduled[1], "a call without a level records none")
	require.Len(t, created, 2)
	assert.Equal(t, protos.PriorityLevel_PRIORITY_LEVEL_BACKGROUND, created["child-set"].GetPriorityLevel())
	assert.Nil(t, created["child-unset"], "a call without a level records none")

	// The child starts with the call's level. Without one it gets the
	// parent's, which has none here, and never the default.
	started := func(id api.InstanceID) *protos.ExecutionStartedEvent {
		t.Helper()
		childHist, histErr := client.GetInstanceHistory(ctx, id)
		require.NoError(t, histErr)
		for _, e := range childHist.GetEvents() {
			if es := e.GetExecutionStarted(); es != nil {
				return es
			}
		}
		require.Fail(t, "no ExecutionStarted event", string(id))
		return nil
	}
	assert.Equal(t, protos.PriorityLevel_PRIORITY_LEVEL_BACKGROUND, started("child-set").GetPriority().GetPriorityLevel())
	assert.Nil(t, started("child-unset").GetPriority())
}
