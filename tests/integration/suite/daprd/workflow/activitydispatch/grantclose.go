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

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(grantclose))
}

// grantclose asserts a slot granted on a stream is freed when that stream
// closes. The proxy keeps the sidecar's only grant from reaching the
// scheduler, so the sidecar holds its slot for a grant that is never used:
// the activity waits and nothing more is granted. Once that scheduler's
// stream closes, the slot is free again and granted, and the activity runs.
type grantclose struct {
	proxied  *proxied
	workflow *workflow.Workflow
}

const grantcloseAppID = "pull-grant-close"

func (g *grantclose) Setup(t *testing.T) []framework.Option {
	configManifest := `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pullgrantclose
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
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, configManifest), daprd.WithAppID(grantcloseAppID)),
	)

	return []framework.Option{
		framework.WithProcesses(append(g.proxied.processes(), g.workflow)...),
	}
}

func (g *grantclose) Run(t *testing.T, ctx context.Context) {
	g.workflow.WaitUntilRunning(t, ctx)

	var started atomic.Int64
	releaseCh := make(chan struct{})
	reg := g.workflow.Registry()
	require.NoError(t, reg.AddWorkflowN("single", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallActivity("slow").Await(nil)
	}))
	require.NoError(t, reg.AddActivityN("slow", func(ctx task.ActivityContext) (any, error) {
		started.Add(1)
		<-releaseCh
		return nil, nil
	}))

	client := g.workflow.BackendClient(t, ctx)
	g.proxied.waitConnected(t, ctx, g.workflow, 1)
	actorType := "dapr.internal.default." + grantcloseAppID + ".activity"

	for _, l := range g.proxied.logs {
		l.swallow.Store(true)
	}
	id, err := client.ScheduleNewWorkflow(ctx, "single", api.WithStartTime(time.Now()))
	require.NoError(t, err)

	// The sidecar grants its slot to the scheduler the activity waits on,
	// which never gets it.
	held := -1
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		for i, l := range g.proxied.logs {
			if l.swallowed.Load() > 0 {
				held = i
			}
		}
		assert.GreaterOrEqual(c, held, 0)
	}, time.Second*20, time.Millisecond*10)
	for _, l := range g.proxied.logs {
		l.swallow.Store(false)
	}

	// The slot stays held by that grant: nothing runs and nothing more is
	// granted, though the activity waits.
	time.Sleep(time.Second * 3)
	assert.Equal(t, int64(0), started.Load())
	assert.Equal(t, 0, g.proxied.grantCount())
	var swallowed int64
	for _, l := range g.proxied.logs {
		swallowed += l.swallowed.Load()
	}
	assert.Equal(t, int64(1), swallowed, "the sidecar granted its one slot once")
	assert.InDelta(t, 1.0, g.proxied.backlog(t, ctx, actorType), 0)

	// Closing the stream the grant was made on frees the slot. It is granted
	// again, and the activity runs once.
	g.proxied.proxies[held].DropWatchJobs()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int64(1), started.Load())
		assert.Equal(c, 1, g.proxied.grantCount())
	}, time.Second*30, time.Millisecond*10)

	close(releaseCh)
	_, err = client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, int64(1), started.Load())
}
