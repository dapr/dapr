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
	"fmt"
	"strings"
	"sync/atomic"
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
	suite.Register(new(rerun))
}

// rerun checks a rerun from an activity or a child called with a level
// dispatches it again at that level, read back from the history.
type rerun struct {
	workflow *workflow.Workflow
}

func (r *rerun) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t,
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
        - name: callsact
          priorityLevel: critical
        - name: callschild
          priorityLevel: critical
`)),
	)

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *rerun) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	var hold atomic.Pointer[chan struct{}]
	shut := func() {
		ch := make(chan struct{})
		hold.Store(&ch)
	}
	open := func() {
		if ch := hold.Swap(nil); ch != nil {
			close(*ch)
		}
	}
	wait := func(ctx context.Context) {
		if ch := hold.Load(); ch != nil {
			select {
			case <-*ch:
			case <-ctx.Done():
			}
		}
	}
	low := protos.PriorityLevel_PRIORITY_LEVEL_LOW
	registry := r.workflow.Registry()
	require.NoError(t, registry.AddActivityN("act", func(ctx task.ActivityContext) (any, error) {
		wait(ctx.Context())
		return nil, nil
	}))
	require.NoError(t, registry.AddWorkflowN("callsact", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallActivity("act", task.WithActivityPriority(low)).Await(nil)
	}))
	require.NoError(t, registry.AddWorkflowN("callschild", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallChildWorkflow("child", task.WithChildWorkflowPriority(low)).Await(nil)
	}))
	require.NoError(t, registry.AddWorkflowN("child", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallActivity("act").Await(nil)
	}))

	client := r.workflow.BackendClient(t, ctx)
	for _, name := range []string{"callsact", "callschild"} {
		_, err := client.ScheduleNewWorkflow(ctx, name, api.WithInstanceID(api.InstanceID(name)))
		require.NoError(t, err)
		meta, err := client.WaitForWorkflowCompletion(ctx, api.InstanceID(name))
		require.NoError(t, err)
		require.True(t, api.WorkflowMetadataIsComplete(meta), name)
	}

	// Both calls are event 0. The rerun dispatches them again from their
	// history events, not from the workflow code. A rerun names the new
	// child <new instance ID>:0000.
	shut()
	_, err := client.RerunWorkflowFromEvent(ctx, "callsact", 0, api.WithRerunNewInstanceID("rerun-act"))
	require.NoError(t, err)
	_, err = client.RerunWorkflowFromEvent(ctx, "callschild", 0, api.WithRerunNewInstanceID("rerun-child"))
	require.NoError(t, err)

	sched := r.workflow.SchedulerClientN(t, ctx, 0)
	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		jobs, listErr := r.workflow.ListActivityReminders(ctx, sched, 0)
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
			// The rerun's activity keeps the call's low over callsact's
			// critical, with the default's weight 2.
			"rerun-act": "LOW 2",
			// The rerun's child starts at the call's low over callschild's
			// critical.
			"rerun-child:0000": "LOW 2",
		}, got)
	}, time.Second*10, time.Millisecond*10)

	open()
	for _, id := range []api.InstanceID{"rerun-act", "rerun-child"} {
		meta, err := client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		assert.True(t, api.WorkflowMetadataIsComplete(meta), string(id))
	}
}
