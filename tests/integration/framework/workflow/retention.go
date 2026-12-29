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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	procworkflow "github.com/dapr/dapr/tests/integration/framework/process/workflow"
)

// RetentionPolicy builds a Configuration from the body of a
// stateRetentionPolicy, given already indented by six spaces.
func RetentionPolicy(t *testing.T, retention string) daprd.Option {
	t.Helper()
	return daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: wfpolicy
spec:
  workflow:
    stateRetentionPolicy:
`+retention)
}

// InstanceRows returns the number of stored state rows of one workflow
// instance.
type InstanceRows func(require.TestingT, string) int

// InstanceRowCounter counts instance rows in the workflow's state store.
func InstanceRowCounter(t *testing.T, ctx context.Context, w *procworkflow.Workflow) InstanceRows {
	t.Helper()
	db := w.DB().GetConnection(t)
	table := w.DB().TableName()
	return func(t require.TestingT, id string) int {
		var n int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE key LIKE ?", "%||"+id+"||%").Scan(&n))
		return n
	}
}

// WaitPurged waits for every state row of an instance to be gone.
func WaitPurged(t *testing.T, rows InstanceRows, id, msg string) {
	t.Helper()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 0, rows(c, id))
	}, time.Second*20, time.Millisecond*10, msg)
}

// SchedulerClient is a client of w's scheduler with the identity of w's app:
// over mTLS when w runs with sentry, as the scheduler then refuses any other.
func SchedulerClient(t *testing.T, ctx context.Context, w *procworkflow.Workflow) schedulerv1pb.SchedulerClient {
	t.Helper()
	if w.Sentry() != nil {
		return w.Scheduler().ClientMTLS(t, ctx, w.Dapr().AppID())
	}
	return w.Scheduler().Client(t, ctx)
}

// ActorJobs lists the scheduler jobs of one actor of w's app.
func ActorJobs(t require.TestingT, ctx context.Context, w *procworkflow.Workflow, client schedulerv1pb.SchedulerClient, actorType, actorID string) []*schedulerv1pb.NamedJob {
	resp, err := client.ListJobs(ctx, &schedulerv1pb.ListJobsRequest{
		Metadata: &schedulerv1pb.JobMetadata{
			Namespace: w.Dapr().Namespace(), AppId: w.Dapr().AppID(),
			Target: &schedulerv1pb.JobTargetMetadata{
				Type: &schedulerv1pb.JobTargetMetadata_Actor{
					Actor: &schedulerv1pb.TargetActorReminder{Type: actorType, Id: actorID},
				},
			},
		},
	})
	require.NoError(t, err)
	return resp.GetJobs()
}

// RetentionDueTime is the due time of an instance's retention reminder, empty
// when it has none.
func RetentionDueTime(t require.TestingT, ctx context.Context, w *procworkflow.Workflow, client schedulerv1pb.SchedulerClient, instanceID string) string {
	jobs := ActorJobs(t, ctx, w, client, actorType(w, "retentioner"), instanceID)
	assert.LessOrEqual(t, len(jobs), 1)
	if len(jobs) == 0 {
		return ""
	}
	return jobs[0].GetJob().GetDueTime()
}

// Resettle has a terminal instance settled again, from its stored state: a
// stray new-event reminder finds its inbox empty, and the actor re-runs what
// the completed run owes, the retention reminder among it. It returns once
// the reminder is consumed.
func Resettle(t *testing.T, ctx context.Context, w *procworkflow.Workflow, client schedulerv1pb.SchedulerClient, instanceID string) {
	t.Helper()
	const name = "new-event-resettle"
	workflowType := actorType(w, "workflow")
	_, err := client.ScheduleJob(ctx, w.Scheduler().JobNowActor(name, w.Dapr().Namespace(), w.Dapr().AppID(), workflowType, instanceID))
	require.NoError(t, err)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, job := range ActorJobs(c, ctx, w, client, workflowType, instanceID) {
			assert.NotEqual(c, name, job.GetName())
		}
	}, time.Second*20, time.Millisecond*10, "the re-settle reminder of %s was not consumed", instanceID)
}

func actorType(w *procworkflow.Workflow, kind string) string {
	return "dapr.internal." + w.Dapr().Namespace() + "." + w.Dapr().AppID() + "." + kind
}
