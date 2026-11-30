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
	suite.Register(new(redirect))
}

// redirect checks the placement service case, where the scheduler does not know
// a workflow's owner. A turn goes to the replica with the most free slots,
// which hands it back with the owner's address, and the scheduler delivers it
// to the owner. A turn for a busy owner waits in the scheduler, not on another
// replica's slot.
type redirect struct {
	sched    *scheduler.Scheduler
	proxies  [2]*proxy.Proxy
	workflow *workflow.Workflow

	// delivered lists the replicas each workflow's turns were delivered to,
	// in order, by instance ID, seen through each replica's own proxy.
	lock      sync.Mutex
	delivered map[string][]int
}

const redirectAppID = "workflow-redirect"

func (r *redirect) Setup(t *testing.T) []framework.Option {
	cfg := func(workflowSlots int) string {
		return fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: workflowredirect
spec:
  workflow:
    maxConcurrentWorkflowInvocations: %d
    maxConcurrentActivityInvocations: 1
    dispatchMode: pull
`, workflowSlots)
	}
	r.delivered = make(map[string][]int)
	r.sched = scheduler.New(t)
	opts := make([]workflow.Option, 0, 6)
	opts = append(opts,
		workflow.WithSchedulerInstance(r.sched),
		workflow.WithPlacementService(),
		workflow.WithSigning(false),
		workflow.WithDaprds(2),
	)
	// Replica 1 has two slots more, so a workflow turn whose owner the
	// scheduler does not know goes there first.
	for i, slots := range []int{1, 3} {
		r.proxies[i] = proxy.New(t, r.sched, proxy.WithWatchJobsResponseFn(func(resp *schedulerv1pb.WatchJobsResponse) {
			actor := resp.GetMetadata().GetTarget().GetActor()
			if strings.HasSuffix(actor.GetType(), ".workflow") {
				r.lock.Lock()
				r.delivered[actor.GetId()] = append(r.delivered[actor.GetId()], i)
				r.lock.Unlock()
			}
		}))
		opts = append(opts, workflow.WithDaprdOptions(i,
			daprd.WithConfigManifests(t, cfg(slots)),
			daprd.WithAppID(redirectAppID),
			daprd.WithSchedulerAddressesReset(r.proxies[i].Address()),
		))
	}
	r.workflow = workflow.New(t, opts...)

	return []framework.Option{
		framework.WithProcesses(r.sched, r.proxies[0], r.proxies[1], r.workflow),
	}
}

func (r *redirect) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	// The placement service places a workflow on its hash ring over the
	// replicas' internal gRPC addresses.
	hosts := make(map[string]*hashing.Host, 2)
	for i := range 2 {
		d := r.workflow.DaprN(i)
		hosts[d.InternalGRPCAddress()] = hashing.NewHost(d.InternalGRPCAddress(), redirectAppID, 0, int64(d.InternalGRPCPort()))
	}
	ring := hashing.NewFromExisting(hosts, 100, hashing.NewVirtualNodesCache())
	ownedBy := func(prefix string, idx int) api.InstanceID {
		for i := 0; ; i++ {
			id := prefix + "-" + strconv.Itoa(i)
			host, err := ring.Get(id)
			require.NoError(t, err)
			if host == r.workflow.DaprN(idx).InternalGRPCAddress() {
				return api.InstanceID(id)
			}
		}
	}
	deliveries := func(id api.InstanceID) []int {
		r.lock.Lock()
		defer r.lock.Unlock()
		return append([]int(nil), r.delivered[string(id)]...)
	}
	backlog := func() float64 {
		return r.sched.Metrics(t, ctx).SumWithLabels("dapr_scheduler_workflow_backlog", "app_id:"+redirectAppID)
	}

	var (
		lock sync.Mutex
		on   = make(map[api.InstanceID]int)
	)
	held := make(chan struct{})
	var heldOnce sync.Once
	release := make(chan struct{})
	for i := range 2 {
		registry := r.workflow.RegistryN(i)
		require.NoError(t, registry.AddWorkflowN("hold", func(ctx *task.WorkflowContext) (any, error) {
			// A start returns once the first workflow turn commits, so hold
			// blocks in its second.
			if err := ctx.CreateTimer(time.Millisecond).Await(nil); err != nil {
				return nil, err
			}
			if !ctx.IsReplaying {
				lock.Lock()
				on[ctx.ID] = i
				lock.Unlock()
				heldOnce.Do(func() { close(held) })
				<-release
			}
			return nil, nil
		}))
		require.NoError(t, registry.AddWorkflowN("work", func(ctx *task.WorkflowContext) (any, error) {
			if !ctx.IsReplaying {
				lock.Lock()
				on[ctx.ID] = i
				lock.Unlock()
			}
			return nil, nil
		}))
	}
	ranOn := func(id api.InstanceID) int {
		lock.Lock()
		defer lock.Unlock()
		return on[id]
	}

	client := r.workflow.BackendClientN(t, ctx, 0)
	r.workflow.BackendClientN(t, ctx, 1)

	// Replica 1 owns and runs its own workflow first, which also shows the
	// scheduler has replica 1's slots before hold starts.
	otherID := ownedBy("work", 1)
	_, err := client.ScheduleNewWorkflow(ctx, "work", api.WithInstanceID(otherID))
	require.NoError(t, err)
	meta, err := client.WaitForWorkflowCompletion(ctx, otherID)
	require.NoError(t, err)
	require.True(t, api.WorkflowMetadataIsComplete(meta))
	assert.Equal(t, 1, ranOn(otherID))

	// hold is owned by replica 0. Its start is delivered to replica 1, which
	// hands it back, and it then goes to replica 0 and holds its one slot.
	// The next turn goes to the owner the scheduler now knows.
	holdID := ownedBy("hold", 0)
	_, err = client.ScheduleNewWorkflow(ctx, "hold", api.WithInstanceID(holdID))
	require.NoError(t, err)
	<-held
	assert.Equal(t, 0, ranOn(holdID), "ran on its owner")
	got := deliveries(holdID)
	require.GreaterOrEqual(t, len(got), 2)
	assert.Equal(t, 1, got[0], "first delivered to the replica with the most free slots")
	assert.Equal(t, []int{0, 0}, got[len(got)-2:], "then to the owner, and the next turn straight to it")

	// A workflow owned by the busy replica 0 is handed back by replica 1 and
	// waits in the scheduler for replica 0's slot. Its start blocks until that
	// first turn commits, so it runs in the background.
	waitingID := ownedBy("work", 0)
	errCh := make(chan error, 1)
	go func() {
		_, err := client.ScheduleNewWorkflow(ctx, "work", api.WithInstanceID(waitingID))
		errCh <- err
	}()
	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		assert.InDelta(col, 1, backlog(), 0)
	}, time.Second*10, time.Millisecond*10)
	assert.Equal(t, []int{1}, deliveries(waitingID), "handed back by replica 1, not sent to the full owner")
	lock.Lock()
	_, ran := on[waitingID]
	lock.Unlock()
	assert.False(t, ran)

	close(release)
	require.NoError(t, <-errCh)
	for _, id := range []api.InstanceID{holdID, waitingID} {
		meta, err := client.WaitForWorkflowCompletion(ctx, id)
		require.NoError(t, err)
		assert.True(t, api.WorkflowMetadataIsComplete(meta))
	}
	assert.Equal(t, 0, ranOn(waitingID), "ran on its owner once its slot freed")
	assert.Equal(t, []int{1, 0}, deliveries(waitingID))
}
