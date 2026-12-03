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

package workflow

import (
	"context"
	"strings"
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
	suite.Register(new(orderingkey))
}

// orderingkey checks the release of a keyed workflow, which runs its first
// turn, is pulled with the workflow's priority like its later turns, and that
// a key still runs its instances one at a time through pull dispatch.
type orderingkey struct {
	workflow *workflow.Workflow
}

func (o *orderingkey) Setup(t *testing.T) []framework.Option {
	o.workflow = workflow.New(t,
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: workflowpullorderingkey
spec:
  workflow:
    maxConcurrentWorkflowInvocations: 4
    maxConcurrentActivityInvocations: 4
    dispatchMode: pull
    priority:
      default:
        priorityLevel: low
        fairnessWeight: 2
      workflows:
        - name: payments
          priorityLevel: critical
          fairnessWeight: 6
`)),
	)

	return []framework.Option{
		framework.WithProcesses(o.workflow),
	}
}

func (o *orderingkey) Run(t *testing.T, ctx context.Context) {
	o.workflow.WaitUntilRunning(t, ctx)

	registry := o.workflow.Registry()
	for _, name := range []string{"orders", "payments", "reports"} {
		require.NoError(t, registry.AddWorkflowN(name, func(*task.WorkflowContext) (any, error) {
			return nil, nil
		}))
	}

	client := o.workflow.BackendClient(t, ctx)
	appID := o.workflow.Dapr().AppID()
	var schedClient schedulerv1.SchedulerClient
	if o.workflow.Signing() {
		schedClient = o.workflow.Scheduler().ClientMTLS(t, ctx, appID)
	} else {
		schedClient = o.workflow.Scheduler().Client(t, ctx)
	}

	// A delayed start keeps its release reminder in the scheduler.
	later := api.WithStartTime(time.Now().Add(time.Hour))
	high5 := api.WithPriority(protos.PriorityLevel_PRIORITY_LEVEL_HIGH, 5)
	orders, err := client.ScheduleNewWorkflow(ctx, "orders", later, high5, api.WithOrdering(api.Ordering{Key: "orders"}))
	require.NoError(t, err)
	payments, err := client.ScheduleNewWorkflow(ctx, "payments", later, high5, api.WithOrdering(api.Ordering{Key: "payments"}))
	require.NoError(t, err)
	reports, err := client.ScheduleNewWorkflow(ctx, "reports", later, api.WithOrdering(api.Ordering{Key: "reports"}))
	require.NoError(t, err)

	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		jobs, listErr := schedClient.ListJobs(ctx, &schedulerv1.ListJobsRequest{
			Metadata: &schedulerv1.JobMetadata{
				Namespace: "default", AppId: appID,
				Target: &schedulerv1.JobTargetMetadata{
					Type: &schedulerv1.JobTargetMetadata_Actor{
						Actor: &schedulerv1.TargetActorReminder{Type: o.workflow.WorkflowActorType(0)},
					},
				},
			},
		})
		if !assert.NoError(col, listErr) {
			return
		}
		releases := make(map[string]*schedulerv1.JobMetadata)
		for _, job := range jobs.GetJobs() {
			if strings.Contains(job.GetName(), "ordering-release-") {
				releases[job.GetMetadata().GetTarget().GetActor().GetId()] = job.GetMetadata()
			}
		}
		if assert.Contains(col, releases, string(orders)) {
			meta := releases[string(orders)]
			// orders has no config entry, so its release carries what it was started with.
			assert.True(col, meta.GetPull())
			assert.Equal(col, schedulerv1.PriorityLevel_PRIORITY_LEVEL_HIGH, meta.GetPriority().GetLevel())
			assert.Equal(col, uint32(5), meta.GetPriority().GetFairnessWeight())
		}
		if assert.Contains(col, releases, string(payments)) {
			meta := releases[string(payments)]
			// payments has a config entry, which beats what it was started with.
			assert.True(col, meta.GetPull())
			assert.Equal(col, schedulerv1.PriorityLevel_PRIORITY_LEVEL_CRITICAL, meta.GetPriority().GetLevel())
			assert.Equal(col, uint32(6), meta.GetPriority().GetFairnessWeight())
		}
		if assert.Contains(col, releases, string(reports)) {
			meta := releases[string(reports)]
			// reports was started with nothing and has no config entry, so it takes the default.
			assert.True(col, meta.GetPull())
			assert.Equal(col, schedulerv1.PriorityLevel_PRIORITY_LEVEL_LOW, meta.GetPriority().GetLevel())
			assert.Equal(col, uint32(2), meta.GetPriority().GetFairnessWeight())
		}
	}, time.Second*10, time.Millisecond*10)

	for _, id := range []api.InstanceID{orders, payments, reports} {
		require.NoError(t, client.TerminateWorkflow(ctx, id))
		_, err = client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
	}

	// Two instances of one key: each is released through a pulled turn and
	// runs to completion, the second once the first is done.
	key := api.WithOrdering(api.Ordering{Key: "run"})
	first, err := client.ScheduleNewWorkflow(ctx, "orders", key)
	require.NoError(t, err)
	second, err := client.ScheduleNewWorkflow(ctx, "orders", key)
	require.NoError(t, err)
	for _, id := range []api.InstanceID{first, second} {
		meta, err := client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus())
	}
}
