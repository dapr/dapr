/*
Copyright 2025 The Dapr Authors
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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/placement/hashing"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler/proxy"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(ownermove))
}

// ownermove checks that, with a placement service, the scheduler follows a
// workflow when placement moves it. A joining replica takes the workflow: its
// next turn goes to the old owner, which redirects it, and later turns go
// straight to the new owner. A workflow that did not move stays put. When the
// joiner leaves, the workflow moves back the same way.
type ownermove struct {
	sched    *scheduler.Scheduler
	proxies  [3]*proxy.Proxy
	workflow *workflow.Workflow

	// delivered lists the replicas each workflow's turns were delivered to,
	// in order, by instance ID, seen through each replica's own proxy.
	lock      sync.Mutex
	delivered map[string][]int
}

const ownermoveAppID = "workflow-ownermove"

func (o *ownermove) Setup(t *testing.T) []framework.Option {
	o.delivered = make(map[string][]int)
	o.sched = scheduler.New(t)
	for i := range 3 {
		o.proxies[i] = proxy.New(t, o.sched, proxy.WithWatchJobsResponseFn(func(resp *schedulerv1pb.WatchJobsResponse) {
			actor := resp.GetMetadata().GetTarget().GetActor()
			if strings.HasSuffix(actor.GetType(), ".workflow") {
				o.lock.Lock()
				o.delivered[actor.GetId()] = append(o.delivered[actor.GetId()], i)
				o.lock.Unlock()
			}
		}))
	}
	// Replica 0 has the most slots, so a turn whose owner the scheduler does
	// not know goes there first. The third replica joins during the test.
	o.workflow = workflow.New(t,
		workflow.WithSchedulerInstance(o.sched),
		workflow.WithPlacementService(),
		workflow.WithSigning(false),
		workflow.WithDaprds(2),
		workflow.WithDaprdOptions(0, o.daprdOptions(t, 3, 0)...),
		workflow.WithDaprdOptions(1, o.daprdOptions(t, 1, 1)...),
	)

	return []framework.Option{
		framework.WithProcesses(o.sched, o.proxies[0], o.proxies[1], o.proxies[2], o.workflow),
	}
}

func (o *ownermove) daprdOptions(t *testing.T, workflowSlots, proxyIdx int) []daprd.Option {
	cfg := fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: workflowownermove
spec:
  workflow:
    maxConcurrentWorkflowInvocations: %d
    maxConcurrentActivityInvocations: 1
    dispatchMode: pull
`, workflowSlots)
	return []daprd.Option{
		daprd.WithConfigManifests(t, cfg),
		daprd.WithAppID(ownermoveAppID),
		daprd.WithSchedulerAddressesReset(o.proxies[proxyIdx].Address()),
	}
}

func (o *ownermove) Run(t *testing.T, ctx context.Context) {
	o.workflow.WaitUntilRunning(t, ctx)

	// The joiner is built now so its address is known. The placement service's
	// hash ring with 2 & 3 replicas says where each workflow lives
	// before and after the join.
	joiner := o.workflow.NewDaprd(t, o.daprdOptions(t, 1, 2)...)
	replicas := []*daprd.Daprd{o.workflow.DaprN(0), o.workflow.DaprN(1), joiner}
	ring := func(n int) *hashing.Consistent {
		hosts := make(map[string]*hashing.Host, n)
		for _, d := range replicas[:n] {
			hosts[d.InternalGRPCAddress()] = hashing.NewHost(d.InternalGRPCAddress(), ownermoveAppID, 0, int64(d.InternalGRPCPort()))
		}
		return hashing.NewFromExisting(hosts, 100, hashing.NewVirtualNodesCache())
	}
	two, three := ring(2), ring(3)
	ownedBy := func(prefix string, inTwo, inThree int) api.InstanceID {
		for i := 0; ; i++ {
			id := prefix + "-" + strconv.Itoa(i)
			hostTwo, err := two.Get(id)
			require.NoError(t, err)
			hostThree, err := three.Get(id)
			require.NoError(t, err)
			if hostTwo == replicas[inTwo].InternalGRPCAddress() && hostThree == replicas[inThree].InternalGRPCAddress() {
				return api.InstanceID(id)
			}
		}
	}
	// moving lives on replica 1, then on the joiner. staying lives on
	// replica 1 throughout.
	movingID, stayingID := ownedBy("moving", 1, 2), ownedBy("staying", 1, 1)

	var (
		runsLock sync.Mutex
		runs     = make(map[api.InstanceID][]int)
	)
	registryFor := func(i int) *task.TaskRegistry {
		registry := task.NewTaskRegistry()
		require.NoError(t, registry.AddWorkflowN("events", func(ctx *task.WorkflowContext) (any, error) {
			// One workflow turn per event, until the last one.
			for {
				if !ctx.IsReplaying {
					runsLock.Lock()
					runs[ctx.ID] = append(runs[ctx.ID], i)
					runsLock.Unlock()
				}
				var payload string
				if err := ctx.WaitForSingleEvent("go", time.Minute*10).Await(&payload); err != nil {
					return nil, err
				}
				if payload == "done" {
					return nil, nil
				}
			}
		}))
		return registry
	}
	client := o.workflow.BackendClientFor(t, ctx, o.workflow.DaprN(0), registryFor(0))
	o.workflow.BackendClientFor(t, ctx, o.workflow.DaprN(1), registryFor(1))
	// The scheduler knows both replicas' slots before anything starts.
	pullSidecars := "actor_type:" + o.workflow.WorkflowActorType(0)
	o.sched.WaitUntilPullSidecars(t, ctx, 2, pullSidecars)

	runsOf := func(id api.InstanceID) []int {
		runsLock.Lock()
		defer runsLock.Unlock()
		return append([]int(nil), runs[id]...)
	}
	deliveries := func(id api.InstanceID) []int {
		o.lock.Lock()
		defer o.lock.Unlock()
		return append([]int(nil), o.delivered[string(id)]...)
	}
	// turn raises an event and returns where the resulting workflow turn
	// ran and the deliveries it took, waiting up to wait for it to run.
	turn := func(id api.InstanceID, payload string, wait time.Duration) (ranOn int, took []int) {
		t.Helper()
		before, beforeDeliveries := len(runsOf(id)), len(deliveries(id))
		require.NoError(t, client.RaiseEvent(ctx, id, "go", api.WithEventPayload(payload)))
		require.EventuallyWithT(t, func(col *assert.CollectT) {
			assert.Greater(col, len(runsOf(id)), before)
		}, wait, time.Millisecond*10)
		return runsOf(id)[before], deliveries(id)[beforeDeliveries:]
	}

	// The start of each workflow goes to replica 0, which has the most free
	// slots, and is handed back to replica 1. Later turns go straight there.
	for _, id := range []api.InstanceID{movingID, stayingID} {
		_, err := client.ScheduleNewWorkflow(ctx, "events", api.WithInstanceID(id))
		require.NoError(t, err)
		require.EventuallyWithT(t, func(col *assert.CollectT) {
			assert.Len(col, runsOf(id), 1)
		}, time.Second*10, time.Millisecond*10)
		assert.Equal(t, []int{1}, runsOf(id), "%s ran on its owner", id)
		// Replica 1's slots may reach the scheduler a moment after its
		// placement does, in which case the start takes one more hop.
		took := deliveries(id)
		require.NotEmpty(t, took)
		assert.Equal(t, 0, took[0], "%s went to replica 0 first, which has the most free slots", id)
		assert.Equal(t, 1, took[len(took)-1], "%s was handed back to replica 1", id)
		for range 2 {
			ranOn, took := turn(id, "", time.Second*10)
			assert.Equal(t, 1, ranOn)
			assert.Equal(t, []int{1}, took, "%s went straight to the learned owner", id)
		}
	}

	// The joiner takes moving from replica 1. Replica 1, the learned owner,
	// still gets the next turn and hands it to the joiner. The joiner's
	// placement table reaches the replicas a moment late, so the first turns
	// after the join may still run on replica 1.
	joiner.Run(t, ctx)
	t.Cleanup(func() { joiner.Cleanup(t) })
	joiner.WaitUntilRunning(t, ctx)
	o.workflow.BackendClientFor(t, ctx, joiner, registryFor(2))
	o.sched.WaitUntilPullSidecars(t, ctx, 3, pullSidecars)

	var moved bool
	for range 50 {
		ranOn, took := turn(movingID, "", time.Second*10)
		if ranOn == 2 {
			// If the joiner's slots reach the scheduler after its placement
			// does, the turn takes regular routing and any replica may forward it.
			require.NotEmpty(t, took)
			assert.Equal(t, 1, took[0], "the old owner got the turn and handed it on")
			assert.Contains(t, []int{0, 1, 2}, took[len(took)-1], "and it reached the new owner, straight or forwarded")
			moved = true
			break
		}
		assert.Equal(t, []int{1}, took, "until placement moves it, replica 1 keeps running it")
		time.Sleep(time.Millisecond * 100)
	}
	require.True(t, moved, "placement never moved the workflow to the joiner")
	for range 2 {
		ranOn, took := turn(movingID, "", time.Second*10)
		assert.Equal(t, 2, ranOn)
		assert.Equal(t, []int{2}, took, "the new owner is remembered")
	}
	ranOn, took := turn(stayingID, "", time.Second*10)
	assert.Equal(t, 1, ranOn)
	assert.Equal(t, []int{1}, took, "a workflow that did not move keeps its learned owner")

	// The joiner leaves and moving goes back to replica 1. Until placement
	// drops the joiner, replicas still name it and the turn is retried, so
	// this one gets longer.
	joiner.Kill(t)
	ranOn, _ = turn(movingID, "", time.Second*40)
	assert.Equal(t, 1, ranOn, "ran on the owner placement moved it back to")
	ranOn, took = turn(movingID, "", time.Second*10)
	assert.Equal(t, 1, ranOn)
	assert.Equal(t, []int{1}, took, "the owner is remembered again")

	for _, id := range []api.InstanceID{movingID, stayingID} {
		require.NoError(t, client.RaiseEvent(ctx, id, "go", api.WithEventPayload("done")))
		meta, err := client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		assert.True(t, api.WorkflowMetadataIsComplete(meta))
	}
}
