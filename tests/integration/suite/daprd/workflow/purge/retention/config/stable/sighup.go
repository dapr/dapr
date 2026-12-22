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

package stable

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/log"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(sighup))
}

const (
	sighupBefore = `
apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: wfstable
spec:
  workflow:
    stateRetentionPolicy:
      anyTerminal: "1h"
      workflows:
        - name: keep
          retainForever: true
`
	sighupAfter = `
apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: wfstable
spec:
  workflow:
    stateRetentionPolicy:
      anyTerminal: "1s"
`
)

// sighup: an instance that completed before a SIGHUP reload keeps the
// retention decision made at completion when it is settled again after the
// reload: a shortened TTL does not move its deadline, and dropping
// retainForever does not give it one.
type sighup struct {
	workflow   *workflow.Workflow
	configFile string
	log        *log.Log
}

func (s *sighup) Setup(t *testing.T) []framework.Option {
	s.configFile = os.WriteFileYaml(t, sighupBefore)
	s.log = log.New()
	s.workflow = workflow.New(t, workflow.WithDaprdOptions(0,
		daprd.WithConfigs(s.configFile),
		daprd.WithExecOptions(exec.WithStdout(s.log), exec.WithStderr(s.log)),
	))
	return []framework.Option{framework.WithProcesses(s.workflow)}
}

func (s *sighup) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)

	reg := s.workflow.Registry()
	for _, name := range []string{"short", "keep"} {
		require.NoError(t, reg.AddWorkflowN(name, func(*task.WorkflowContext) (any, error) {
			return nil, nil
		}))
	}
	cl := s.workflow.BackendClient(t, ctx)
	rows := fworkflow.InstanceRowCounter(t, ctx, s.workflow)

	appID := s.workflow.Dapr().AppID()
	workflowType := "dapr.internal.default." + appID + ".workflow"
	retentionerType := "dapr.internal.default." + appID + ".retentioner"
	sched := s.workflow.Scheduler()
	// Signing turns mTLS on, and the scheduler then serves mTLS clients only.
	var schedClient schedulerv1pb.SchedulerClient
	if s.workflow.Signing() {
		schedClient = sched.ClientMTLS(t, ctx, appID)
	} else {
		schedClient = sched.Client(t, ctx)
	}
	actorJobs := func(c require.TestingT, actorType string, id api.InstanceID) []*schedulerv1pb.NamedJob {
		resp, err := schedClient.ListJobs(ctx, &schedulerv1pb.ListJobsRequest{
			Metadata: &schedulerv1pb.JobMetadata{
				Namespace: "default", AppId: appID,
				Target: &schedulerv1pb.JobTargetMetadata{
					Type: &schedulerv1pb.JobTargetMetadata_Actor{
						Actor: &schedulerv1pb.TargetActorReminder{Type: actorType, Id: string(id)},
					},
				},
			},
		})
		require.NoError(c, err)
		return resp.GetJobs()
	}
	// retentionDueTime is the due time of an instance's retention reminder,
	// empty when it has none.
	retentionDueTime := func(c require.TestingT, id api.InstanceID) string {
		jobs := actorJobs(c, retentionerType, id)
		assert.LessOrEqual(c, len(jobs), 1)
		if len(jobs) == 0 {
			return ""
		}
		return jobs[0].GetJob().GetDueTime()
	}

	short, err := cl.ScheduleNewWorkflow(ctx, "short", api.WithInstanceID("stable-short"))
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, short)
	require.NoError(t, err)
	keep, err := cl.ScheduleNewWorkflow(ctx, "keep", api.WithInstanceID("stable-keep"))
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, keep)
	require.NoError(t, err)

	var shortDue string
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		shortDue = retentionDueTime(c, short)
		assert.NotEmpty(c, shortDue)
	}, time.Second*10, time.Millisecond*10)
	assert.Empty(t, retentionDueTime(t, keep), "retainForever schedules no purge")

	os.WriteFileTo(t, s.configFile, sighupAfter)
	s.log.Reset()
	s.workflow.Dapr().SignalHUP(t)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, s.log.Contains("dapr initialized. Status: Running"))
	}, time.Second*20, time.Millisecond*10)
	s.workflow.WaitUntilRunning(t, ctx)
	cl = s.workflow.BackendClient(t, ctx)

	// A stray new-event reminder on a terminal instance settles it again:
	// its inbox is empty, so the actor re-creates the retention reminder.
	for _, id := range []api.InstanceID{short, keep} {
		_, err = schedClient.ScheduleJob(ctx, sched.JobNowActor("new-event-resettle", "default", appID, workflowType, string(id)))
		require.NoError(t, err)
	}
	for _, id := range []api.InstanceID{short, keep} {
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			for _, job := range actorJobs(c, workflowType, id) {
				assert.NotEqual(c, "new-event-resettle", job.GetName())
			}
		}, time.Second*20, time.Millisecond*10, "the re-settle reminder was not consumed")
	}

	// An instance completing after the reload gets the 1s TTL: once it is
	// purged, a moved deadline would have purged the earlier ones too.
	after, err := cl.ScheduleNewWorkflow(ctx, "short", api.WithInstanceID("stable-after"))
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, after)
	require.NoError(t, err)
	fworkflow.WaitPurged(t, rows, string(after), "the reloaded TTL did not purge a new instance")

	assert.Equal(t, shortDue, retentionDueTime(t, short), "the re-settle moved the deadline")
	assert.Positive(t, rows(t, string(short)), "an instance was purged by a TTL reloaded after it completed")
	assert.Empty(t, retentionDueTime(t, keep), "the re-settle scheduled a purge for a retainForever instance")
	assert.Positive(t, rows(t, string(keep)), "a retainForever instance was purged after a reload")
}
