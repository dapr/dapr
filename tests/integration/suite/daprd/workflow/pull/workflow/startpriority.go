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
	suite.Register(new(startpriority))
}

// startpriority checks a pulled workflow turn carries what the workflow was
// started with when it has no config entry, and its config entry when it has
// one.
type startpriority struct {
	workflow *workflow.Workflow
}

func (s *startpriority) Setup(t *testing.T) []framework.Option {
	s.workflow = workflow.New(t,
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: workflowpullstartpriority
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
		framework.WithProcesses(s.workflow),
	}
}

func (s *startpriority) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)

	registry := s.workflow.Registry()
	for _, name := range []string{"orders", "payments", "reports"} {
		require.NoError(t, registry.AddWorkflowN(name, func(ctx *task.WorkflowContext) (any, error) {
			return nil, ctx.CreateTimer(time.Hour).Await(nil)
		}))
	}

	client := s.workflow.BackendClient(t, ctx)
	appID := s.workflow.Dapr().AppID()
	var schedClient schedulerv1.SchedulerClient
	if s.workflow.Signing() {
		schedClient = s.workflow.Scheduler().ClientMTLS(t, ctx, appID)
	} else {
		schedClient = s.workflow.Scheduler().Client(t, ctx)
	}

	high5 := api.WithPriority(protos.PriorityLevel_PRIORITY_LEVEL_HIGH, 5)
	orders, err := client.ScheduleNewWorkflow(ctx, "orders", high5)
	require.NoError(t, err)
	payments, err := client.ScheduleNewWorkflow(ctx, "payments", high5)
	require.NoError(t, err)
	reports, err := client.ScheduleNewWorkflow(ctx, "reports")
	require.NoError(t, err)

	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		jobs, err := schedClient.ListJobs(ctx, &schedulerv1.ListJobsRequest{
			Metadata: &schedulerv1.JobMetadata{
				Namespace: "default", AppId: appID,
				Target: &schedulerv1.JobTargetMetadata{
					Type: &schedulerv1.JobTargetMetadata_Actor{
						Actor: &schedulerv1.TargetActorReminder{Type: s.workflow.WorkflowActorType(0)},
					},
				},
			},
		})
		if !assert.NoError(col, err) {
			return
		}
		timers := make(map[string]*schedulerv1.JobMetadata)
		for _, job := range jobs.GetJobs() {
			if strings.Contains(job.GetName(), "timer-") {
				timers[job.GetMetadata().GetTarget().GetActor().GetId()] = job.GetMetadata()
			}
		}
		if assert.Contains(col, timers, string(orders)) {
			meta := timers[string(orders)]
			// orders has no config entry, so its workflow turn carries what it was started with.
			assert.True(col, meta.GetPull())
			assert.Equal(col, schedulerv1.PriorityLevel_PRIORITY_LEVEL_HIGH, meta.GetPriority().GetLevel())
			assert.Equal(col, uint32(5), meta.GetPriority().GetFairnessWeight())
		}
		if assert.Contains(col, timers, string(payments)) {
			meta := timers[string(payments)]
			// payments has a config entry, which beats what it was started with.
			assert.Equal(col, schedulerv1.PriorityLevel_PRIORITY_LEVEL_CRITICAL, meta.GetPriority().GetLevel())
			assert.Equal(col, uint32(6), meta.GetPriority().GetFairnessWeight())
		}
		if assert.Contains(col, timers, string(reports)) {
			meta := timers[string(reports)]
			// reports was started with nothing and has no config entry, so it takes the default.
			assert.Equal(col, schedulerv1.PriorityLevel_PRIORITY_LEVEL_LOW, meta.GetPriority().GetLevel())
			assert.Equal(col, uint32(2), meta.GetPriority().GetFairnessWeight())
		}
	}, time.Second*10, time.Millisecond*10)

	for _, id := range []api.InstanceID{orders, payments, reports} {
		require.NoError(t, client.TerminateWorkflow(ctx, id))
		_, err := client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
	}
}
