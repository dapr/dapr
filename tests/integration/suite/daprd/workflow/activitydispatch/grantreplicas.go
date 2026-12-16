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

package activitydispatch

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(grantreplicas))
}

// grantreplicas asserts one sidecar's slots are granted by demand across
// three scheduler replicas. Each scheduler tells the sidecar how many
// activities wait for it, and the sidecar grants each free slot to one of
// them, so no more activities run than it has slots. Every grant is used: no
// grant goes beyond what waits, so none comes back. Every pull delivery is
// run once and succeeds: none is refused and queued again.
type grantreplicas struct {
	proxied  *proxied
	workflow *workflow.Workflow
}

const grantreplicasAppID = "pull-grant-replicas"

func (g *grantreplicas) Setup(t *testing.T) []framework.Option {
	configManifest := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pullgrantreplicas
spec:
  workflow:
    maxConcurrentActivityInvocations: 4
    activityDispatchMode: pull
`
	g.proxied = newProxied(t)
	g.workflow = workflow.New(t,
		workflow.WithSchedulerInstance(g.proxied.schedulers.SchedulerN(t, 0)),
		workflow.WithSchedulerAddress(g.proxied.proxies[0].Address()),
		workflow.WithSigning(false),
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, configManifest), daprd.WithAppID(grantreplicasAppID)),
	)

	return []framework.Option{
		framework.WithProcesses(append(g.proxied.processes(), g.workflow)...),
	}
}

func (g *grantreplicas) Run(t *testing.T, ctx context.Context) {
	g.workflow.WaitUntilRunning(t, ctx)

	const (
		slots = 4
		total = 12
	)

	var started, running, peak atomic.Int64
	releaseCh := make(chan struct{})
	reg := g.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("fanout", func(ctx *task.WorkflowContext) (any, error) {
		tasks := make([]task.Task, total)
		for i := range tasks {
			tasks[i] = ctx.CallActivity("slow")
		}
		for _, tk := range tasks {
			if err := tk.Await(nil); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}))
	require.NoError(t, reg.AddActivityN("slow", func(ctx task.ActivityContext) (any, error) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		started.Add(1)
		<-releaseCh
		running.Add(-1)
		return nil, nil
	}))

	client := g.workflow.BackendClient(t, ctx)
	g.proxied.waitConnected(t, ctx, g.workflow, 1)

	actorType := "dapr.internal.default." + grantreplicasAppID + ".activity"
	id, err := client.ScheduleNewWorkflow(ctx, "fanout", api.WithStartTime(time.Now()))
	require.NoError(t, err)

	// The slots fill and the other activities wait in the schedulers, each of
	// which tells the sidecar how many wait for it.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int64(slots), started.Load())
		var waiting uint32
		for i, l := range g.proxied.logs {
			st := l.state()
			waiting += st.waiting
			backlog := g.proxied.schedulers.SchedulerN(t, i).Metrics(t, ctx).SumWithLabels("dapr_scheduler_pull_backlog", "actor_type:"+actorType)
			assert.InDelta(c, float64(st.waiting), backlog, 0, "scheduler %d", i)
		}
		assert.Equal(c, uint32(total-slots), waiting)
	}, time.Second*30, time.Millisecond*50)
	time.Sleep(time.Second)
	assert.Equal(t, int64(slots), started.Load(), "no more activities run than the sidecar has slots")

	// Each finished activity frees one slot, granted to one scheduler, which
	// starts exactly one more.
	for i := slots; i < total; i++ {
		releaseCh <- struct{}{}
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Equal(c, int64(i+1), started.Load())
		}, time.Second*20, time.Millisecond*10)
	}
	close(releaseCh)
	_, err = client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, int64(total), started.Load())
	assert.LessOrEqual(t, peak.Load(), int64(slots))

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		var granted, used, returned uint32
		var deliveries []string
		var results []schedulerv1pb.WatchJobsRequestResultStatus
		schedulersGranted := 0
		for _, l := range g.proxied.logs {
			st := l.state()
			granted += st.granted
			used += st.used
			returned += st.returned
			deliveries = append(deliveries, st.deliveries...)
			results = append(results, st.results...)
			if st.granted > 0 {
				schedulersGranted++
			}
		}
		assert.Equal(c, uint32(total), granted, "one grant per activity")
		assert.Equal(c, uint32(total), used, "every grant is used by a delivery")
		assert.Equal(c, uint32(0), returned, "no grant goes beyond what waits")
		assert.Greater(c, schedulersGranted, 1, "the activities wait on more than one scheduler")
		assert.Len(c, deliveries, total, "every activity is delivered once: none is refused and delivered again")
		if assert.Len(c, results, total) {
			for _, r := range results {
				assert.Equal(c, schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS, r)
			}
		}
	}, time.Second*10, time.Millisecond*50)
}
