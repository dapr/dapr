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
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/hashing/rendezvous"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(owner))
}

// owner checks a workflow turn waits for its owner's slot when the scheduler
// serves placement. The other replica's free slot does not take it, and the
// critical turn runs first when the owner's slot frees. An activity of the held
// workflow runs on the replica with more free activity slots.
type owner struct {
	workflow *workflow.Workflow
}

const ownerAppID = "workflow-owner"

func (o *owner) Setup(t *testing.T) []framework.Option {
	cfg := func(activitySlots int) string {
		return fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: workflowowner
spec:
  workflow:
    maxConcurrentWorkflowInvocations: 1
    maxConcurrentActivityInvocations: %d
    dispatchMode: pull
    priority:
      workflows:
        - name: reports
          priorityLevel: low
        - name: payments
          priorityLevel: critical
`, activitySlots)
	}
	o.workflow = workflow.New(t,
		workflow.WithSchedulerPlacement(),
		workflow.WithDaprds(2),
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, cfg(1)), daprd.WithAppID(ownerAppID)),
		workflow.WithDaprdOptions(1, daprd.WithConfigManifests(t, cfg(2)), daprd.WithAppID(ownerAppID)),
	)

	return []framework.Option{
		framework.WithProcesses(o.workflow),
	}
}

func (o *owner) Run(t *testing.T, ctx context.Context) {
	o.workflow.WaitUntilRunning(t, ctx)

	// The scheduler places a workflow on the replica its ID hashes to over
	// the replicas' internal gRPC addresses.
	table := rendezvous.New([]string{o.workflow.DaprN(0).InternalGRPCAddress(), o.workflow.DaprN(1).InternalGRPCAddress()})
	ownedBy := func(prefix string, idx int) api.InstanceID {
		for i := 0; ; i++ {
			id := prefix + "-" + strconv.Itoa(i)
			if host, _ := table.Lookup(id); host == o.workflow.DaprN(idx).InternalGRPCAddress() {
				return api.InstanceID(id)
			}
		}
	}
	holdID, reportsID, paymentsID := ownedBy("hold", 0), ownedBy("reports", 0), ownedBy("payments", 0)
	otherID := ownedBy("other", 1)

	var (
		lock sync.Mutex
		ran  []string
		on   = make(map[string]int)
	)
	held := make(chan struct{})
	worked := make(chan struct{})
	var heldOnce, workedOnce sync.Once
	release := make(chan struct{})
	for i := range 2 {
		registry := o.workflow.RegistryN(i)
		require.NoError(t, registry.AddWorkflowN("hold", func(ctx *task.WorkflowContext) (any, error) {
			// A start returns once the first workflow turn commits, so hold
			// blocks in its second. The activity runs meanwhile.
			work := ctx.CallActivity("work")
			if err := ctx.CreateTimer(time.Millisecond).Await(nil); err != nil {
				return nil, err
			}
			if !ctx.IsReplaying {
				// A redelivered workflow turn runs this again.
				heldOnce.Do(func() { close(held) })
				<-release
			}
			return nil, work.Await(nil)
		}))
		require.NoError(t, registry.AddActivityN("work", func(task.ActivityContext) (any, error) {
			lock.Lock()
			on["work"] = i
			lock.Unlock()
			workedOnce.Do(func() { close(worked) })
			<-release
			return nil, nil
		}))
		for _, name := range []string{"reports", "payments", "other"} {
			require.NoError(t, registry.AddWorkflowN(name, func(ctx *task.WorkflowContext) (any, error) {
				if !ctx.IsReplaying {
					lock.Lock()
					if name != "other" {
						ran = append(ran, name)
					}
					on[name] = i
					lock.Unlock()
				}
				return nil, nil
			}))
		}
	}

	client := o.workflow.BackendClientN(t, ctx, 0)
	o.workflow.BackendClientN(t, ctx, 1)

	_, err := client.ScheduleNewWorkflow(ctx, "hold", api.WithInstanceID(holdID))
	require.NoError(t, err)
	<-held
	<-worked

	_, err = client.ScheduleNewWorkflow(ctx, "other", api.WithInstanceID(otherID))
	require.NoError(t, err)
	meta, err := client.WaitForWorkflowCompletion(ctx, otherID)
	require.NoError(t, err)
	require.True(t, api.WorkflowMetadataIsComplete(meta))

	backlog := func(want float64) {
		t.Helper()
		assert.EventuallyWithT(t, func(col *assert.CollectT) {
			assert.InDelta(col, want, o.workflow.Scheduler().Metrics(t, ctx).SumWithLabels(
				"dapr_scheduler_workflow_backlog", "app_id:"+ownerAppID), 0)
		}, time.Second*10, time.Millisecond*10)
	}
	errCh := make(chan error, 2)
	for i, start := range []struct {
		name string
		id   api.InstanceID
	}{{"reports", reportsID}, {"payments", paymentsID}} {
		go func() {
			_, err := client.ScheduleNewWorkflow(ctx, start.name,
				api.WithInstanceID(start.id))
			errCh <- err
		}()
		backlog(float64(i + 1))
	}
	lock.Lock()
	assert.Empty(t, ran)
	lock.Unlock()

	close(release)
	for range 2 {
		require.NoError(t, <-errCh)
	}
	for _, id := range []api.InstanceID{holdID, reportsID, paymentsID} {
		meta, err := client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		assert.True(t, api.WorkflowMetadataIsComplete(meta))
	}

	lock.Lock()
	defer lock.Unlock()
	assert.Equal(t, []string{"payments", "reports"}, ran)
	assert.Equal(t, 1, on["work"], "an activity is not bound to the owner and takes the replica with more free activity slots")
	delete(on, "work")
	assert.Equal(t, map[string]int{"reports": 0, "payments": 0, "other": 1}, on, "the owners this test picked are the ones placement picked")
}
