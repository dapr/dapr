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

package multiapp

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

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
	suite.Register(new(calllevel))
}

// calllevel checks an activity, a child and a detached workflow on another
// app called with a level run at it with that app's default weight, unless
// that app has a config entry for the name, whose level wins.
type calllevel struct {
	workflow *workflow.Workflow
}

func (c *calllevel) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithFastPath(false),
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: caller
spec:
  workflow:
    maxConcurrentWorkflowInvocations: 10
    maxConcurrentActivityInvocations: 10
    activityDispatchMode: pull
`)),
		workflow.WithDaprdOptions(1, daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: callee
spec:
  workflow:
    maxConcurrentWorkflowInvocations: 10
    maxConcurrentActivityInvocations: 10
    activityDispatchMode: pull
    priority:
      default:
        priorityLevel: background
        fairnessWeight: 3
      workflows:
        - name: child-config
          priorityLevel: critical
        - name: detached-config
          priorityLevel: critical
      activities:
        - name: act-config
          priorityLevel: critical
`)),
	)

	return []framework.Option{
		framework.WithProcesses(c.workflow),
	}
}

func (c *calllevel) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)
	callee := c.workflow.DaprN(1).AppID()
	low := protos.PriorityLevel_PRIORITY_LEVEL_LOW

	release := make(chan struct{})
	park := func(ctx task.ActivityContext) (any, error) {
		select {
		case <-release:
		case <-ctx.Context().Done():
		}
		return nil, nil
	}
	reg1 := c.workflow.RegistryN(1)
	require.NoError(t, reg1.AddActivityN("act", park))
	require.NoError(t, reg1.AddActivityN("act-config", park))
	for _, name := range []string{"child", "child-config", "detached", "detached-config"} {
		require.NoError(t, reg1.AddWorkflowN(name, func(ctx *task.WorkflowContext) (any, error) {
			return nil, ctx.CallActivity("act").Await(nil)
		}))
	}
	require.NoError(t, c.workflow.RegistryN(0).AddWorkflowN("parent", func(ctx *task.WorkflowContext) (any, error) {
		var name string
		if err := ctx.GetInput(&name); err != nil {
			return nil, err
		}
		if strings.HasPrefix(name, "detached") {
			_, err := ctx.ScheduleNewDetachedWorkflow(name,
				task.WithDetachedWorkflowAppID(callee),
				task.WithDetachedWorkflowInstanceID("d-"+name),
				task.WithDetachedWorkflowPriority(low))
			return nil, err
		}
		if strings.HasPrefix(name, "child") {
			return nil, ctx.CallChildWorkflow(name,
				task.WithChildWorkflowAppID(callee),
				task.WithChildWorkflowInstanceID("c-"+name),
				task.WithChildWorkflowPriority(low)).Await(nil)
		}
		return nil, ctx.CallActivity(name,
			task.WithActivityAppID(callee),
			task.WithActivityPriority(low)).Await(nil)
	}))

	client := c.workflow.BackendClientN(t, ctx, 0)
	client1 := c.workflow.BackendClientN(t, ctx, 1)
	names := []string{"act", "act-config", "child", "child-config", "detached", "detached-config"}
	for _, name := range names {
		_, err := client.ScheduleNewWorkflow(ctx, "parent",
			api.WithInstanceID(api.InstanceID("p-"+name)),
			api.WithInput(name))
		require.NoError(t, err)
	}

	sched := c.workflow.SchedulerClientN(t, ctx, 1)
	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		jobs, listErr := c.workflow.ListActivityReminders(ctx, sched, 1)
		if !assert.NoError(col, listErr) {
			return
		}
		got := make(map[string]string, len(jobs))
		for _, job := range jobs {
			meta := job.GetMetadata()
			id, _, _ := strings.Cut(meta.GetTarget().GetActor().GetId(), "::")
			got[id] = fmt.Sprintf("%s %d", strings.TrimPrefix(meta.GetPriority().GetLevel().String(), "PRIORITY_LEVEL_"), meta.GetPriority().GetFairnessWeight())
		}
		assert.Equal(col, map[string]string{
			// No config entry on app 1: the call's low, with app 1's default weight 3.
			"p-act":      "LOW 3",
			"c-child":    "LOW 3",
			"d-detached": "LOW 3",
			// App 1's config entry level beats the call's, its weight from app 1's default.
			"p-act-config":      "CRITICAL 3",
			"c-child-config":    "CRITICAL 3",
			"d-detached-config": "CRITICAL 3",
		}, got)
	}, time.Second*10, time.Millisecond*10)

	close(release)
	for _, name := range names {
		meta, err := client.WaitForWorkflowCompletion(ctx, api.InstanceID("p-"+name))
		require.NoError(t, err)
		assert.True(t, api.WorkflowMetadataIsComplete(meta), name)
	}
	for _, id := range []api.InstanceID{"d-detached", "d-detached-config"} {
		meta, err := client1.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		assert.True(t, api.WorkflowMetadataIsComplete(meta), string(id))
	}
}
