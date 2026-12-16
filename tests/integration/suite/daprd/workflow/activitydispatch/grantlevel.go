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
)

func init() {
	suite.Register(new(grantlevel))
}

// grantlevel asserts a freed slot goes to the scheduler with the highest
// level waiting, across scheduler replicas. The sidecar's one slot stays busy
// while low activities wait on every scheduler. Each round adds one high
// activity, which lands on a scheduler by its job's hash. When the running
// activity finishes, the sidecar grants its slot to the scheduler reporting
// high, which runs the high activity, and that holds the slot for the next
// round. A sidecar that ignored levels would take the schedulers with work
// waiting in turn, whatever their level. It would pick the right one in a
// round one time in three when low activities wait on all three schedulers,
// and at most two times in three when one of them has none. It would pass
// all eight rounds at most once in 256 runs.
type grantlevel struct {
	proxied  *proxied
	workflow *workflow.Workflow
}

const grantlevelAppID = "pull-grant-level"

func (g *grantlevel) Setup(t *testing.T) []framework.Option {
	configManifest := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pullgrantlevel
spec:
  workflow:
    maxConcurrentActivityInvocations: 1
    activityDispatchMode: pull
    priority:
      activities:
        - name: high
          priorityLevel: high
        - name: low
          priorityLevel: low
`
	g.proxied = newProxied(t)
	g.workflow = workflow.New(t,
		workflow.WithSchedulerInstance(g.proxied.schedulers.SchedulerN(t, 0)),
		workflow.WithSchedulerAddress(g.proxied.proxies[0].Address()),
		workflow.WithSigning(false),
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, configManifest), daprd.WithAppID(grantlevelAppID)),
	)

	return []framework.Option{
		framework.WithProcesses(append(g.proxied.processes(), g.workflow)...),
	}
}

func (g *grantlevel) Run(t *testing.T, ctx context.Context) {
	g.workflow.WaitUntilRunning(t, ctx)

	const (
		// Enough low activities that, hashed over three schedulers, some
		// wait on a scheduler other than the high one's.
		lows   = 12
		rounds = 8
	)

	h := newHeld(t, g.workflow.Registry(), "blocker", "low", "high")
	client := g.workflow.BackendClient(t, ctx)
	g.proxied.waitConnected(t, ctx, g.workflow, 1)
	actorType := "dapr.internal.default." + grantlevelAppID + ".activity"

	// waitWaiting waits until the schedulers report want waiting, and returns
	// the index of the one reporting high, or -1.
	waitWaiting := func(want uint32) int {
		t.Helper()
		highIdx := -1
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.InDelta(c, float64(want), g.proxied.backlog(t, ctx, actorType), 0)
			var waiting uint32
			highIdx = -1
			for i, l := range g.proxied.logs {
				st := l.state()
				waiting += st.waiting
				if st.level == schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_HIGH {
					assert.Equal(c, -1, highIdx, "only one scheduler holds the high activity")
					highIdx = i
				}
			}
			assert.Equal(c, want, waiting, "the sidecar was told of every waiting activity")
		}, time.Second*30, time.Millisecond*50)
		return highIdx
	}

	ids := make([]api.InstanceID, 0, 2+rounds)
	ids = append(ids, h.call(t, ctx, client, "blocker", 1))
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, []string{"blocker"}, h.names())
	}, time.Second*20, time.Millisecond*10)
	ids = append(ids, h.call(t, ctx, client, "low", lows))
	require.Equal(t, -1, waitWaiting(lows))

	for round := range rounds {
		ids = append(ids, h.call(t, ctx, client, "high", 1))
		highIdx := waitWaiting(lows + 1)
		require.GreaterOrEqual(t, highIdx, 0, "round %d: a scheduler reports the high activity waiting", round)
		lowElsewhere := false
		for i, l := range g.proxied.logs {
			if st := l.state(); i != highIdx && st.waiting > 0 {
				assert.Equal(t, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_LOW, st.level, "round %d: scheduler %d", round, i)
				lowElsewhere = true
			}
		}
		require.True(t, lowElsewhere, "round %d: low activities wait on another scheduler than the high one", round)

		granted := g.proxied.grantCount()
		if round == 0 {
			assert.Equal(t, 1, granted, "only the blocker was granted a slot")
			time.Sleep(time.Second)
			assert.Equal(t, []string{"blocker"}, h.names(), "nothing else runs while the only slot is busy")
		} else {
			// The sidecar takes in the high demand before the slot frees.
			time.Sleep(time.Millisecond * 250)
		}

		// The running activity finishes: its slot goes to the scheduler
		// reporting high.
		h.release <- struct{}{}
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Len(c, h.names(), round+2)
		}, time.Second*20, time.Millisecond*10)
		assert.Equal(t, "high", h.names()[round+1], "round %d: the highest waiting level gets the slot", round)
		if grants := g.proxied.grantsSince(granted); assert.NotEmpty(t, grants) {
			assert.Equal(t, highIdx, grants[0], "round %d: the slot is granted to the scheduler reporting high", round)
		}
	}

	close(h.release)
	for _, id := range ids {
		_, err := client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
	}
	assert.Len(t, h.names(), 1+lows+rounds)
}
