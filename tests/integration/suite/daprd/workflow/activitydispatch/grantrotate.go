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
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
)

func init() {
	suite.Register(new(grantrotate))
}

// grantrotate asserts schedulers waiting at the same level take the
// sidecar's slots in turn, across scheduler replicas. The sidecar's one slot
// is busy while activities of one level wait on every scheduler. As the slot
// frees again and again, each scheduler still waiting is granted it once
// before any is granted it again.
type grantrotate struct {
	proxied  *proxied
	workflow *workflow.Workflow
}

const grantrotateAppID = "pull-grant-rotate"

func (g *grantrotate) Setup(t *testing.T) []framework.Option {
	configManifest := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pullgrantrotate
spec:
  workflow:
    maxConcurrentActivityInvocations: 1
    activityDispatchMode: pull
`
	g.proxied = newProxied(t)
	g.workflow = workflow.New(t,
		workflow.WithSchedulerInstance(g.proxied.schedulers.SchedulerN(t, 0)),
		workflow.WithSchedulerAddress(g.proxied.proxies[0].Address()),
		workflow.WithSigning(false),
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, configManifest), daprd.WithAppID(grantrotateAppID)),
	)

	return []framework.Option{
		framework.WithProcesses(append(g.proxied.processes(), g.workflow)...),
	}
}

func (g *grantrotate) Run(t *testing.T, ctx context.Context) {
	g.workflow.WaitUntilRunning(t, ctx)

	const works = 12

	h := newHeld(t, g.workflow.Registry(), "blocker", "work")
	client := g.workflow.BackendClient(t, ctx)
	g.proxied.waitConnected(t, ctx, g.workflow, 1)
	actorType := "dapr.internal.default." + grantrotateAppID + ".activity"

	blocker := h.call(t, ctx, client, "blocker", 1)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, []string{"blocker"}, h.names())
	}, time.Second*20, time.Millisecond*10)
	granted := g.proxied.grantCount()
	work := h.call(t, ctx, client, "work", works)

	remaining := make([]uint32, len(g.proxied.logs))
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, float64(works), g.proxied.backlog(t, ctx, actorType), 0)
		var waiting uint32
		for i, l := range g.proxied.logs {
			remaining[i] = l.state().waiting
			waiting += remaining[i]
		}
		assert.Equal(c, uint32(works), waiting, "the sidecar was told of every waiting activity")
	}, time.Second*30, time.Millisecond*50)
	schedulersWaiting := 0
	for _, w := range remaining {
		if w > 0 {
			schedulersWaiting++
		}
	}
	require.Greater(t, schedulersWaiting, 1, "the activities wait on more than one scheduler: %v", remaining)

	// Each finished activity frees the slot for exactly one more.
	for i := range works {
		h.release <- struct{}{}
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Len(c, h.names(), i+2)
		}, time.Second*20, time.Millisecond*10)
	}
	close(h.release)
	for _, id := range []api.InstanceID{blocker, work} {
		_, err := client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
	}

	initial := slices.Clone(remaining)
	grants := g.proxied.grantsSince(granted)
	require.Len(t, grants, works, "one grant per activity")
	lastAt := make(map[int]int)
	for j, s := range grants {
		if prev, ok := lastAt[s]; ok {
			for other, left := range remaining {
				if other != s && left > 0 {
					require.Contains(t, grants[prev+1:j], other,
						"scheduler %d, still waiting, is granted before scheduler %d is granted again: grants %v, waiting at first %v",
						other, s, grants, initial)
				}
			}
		}
		require.Positive(t, remaining[s], "no grant beyond what waits: grants %v", grants)
		remaining[s]--
		lastAt[s] = j
	}
}
