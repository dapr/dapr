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

package schedulerrestart

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	procgrpc "github.com/dapr/dapr/tests/integration/framework/process/grpc"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler/proxy"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(hostchange))
}

// hostchange changes the scheduler host list while a workflow turn is
// creating the reminder of its activity, with the create stored by the
// scheduler but not yet answered and the activity already running. The
// scheduler the turn came from stays in the list, so the turn must not be
// canceled: a canceled turn runs again, schedules the activity a second time
// under a new execution ID, and the activity runs twice at once.
type hostchange struct {
	sched    *scheduler.Scheduler
	proxy    *proxy.Proxy
	hosts    *hostList
	workflow *workflow.Workflow

	holding  atomic.Bool
	held     chan struct{}
	release  chan struct{}
	canceled atomic.Bool
}

func (h *hostchange) Setup(t *testing.T) []framework.Option {
	h.held = make(chan struct{})
	h.release = make(chan struct{})

	h.sched = scheduler.New(t)
	h.proxy = proxy.New(t, h.sched, proxy.WithScheduledJobFn(func(ctx context.Context, req *schedulerv1pb.ScheduleJobRequest) {
		if !strings.Contains(req.GetName(), "run-activity") || !h.holding.CompareAndSwap(false, true) {
			return
		}
		close(h.held)
		select {
		case <-h.release:
		case <-ctx.Done():
			h.canceled.Store(true)
		}
	}))

	// The sidecar watches hosts on a server of this test, which first lists
	// only the proxy, so that every job stream and call goes through it.
	h.hosts = &hostList{addrs: []string{h.proxy.Address()}, changed: make(chan struct{})}
	hostsSrv := procgrpc.New(t,
		procgrpc.WithRegister(func(s *grpc.Server) {
			schedulerv1pb.RegisterSchedulerServer(s, h.hosts)
		}),
		// As the scheduler does, allow the sidecar's keepalive pings.
		procgrpc.WithServerOption(func(*testing.T, context.Context) grpc.ServerOption {
			return grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
				MinTime:             time.Second * 5,
				PermitWithoutStream: true,
			})
		}),
	)

	h.workflow = workflow.New(t,
		workflow.WithSchedulerInstance(h.sched),
		workflow.WithSchedulerAddress(hostsSrv.Address(t)),
		// The turn must create the activity's reminder, which the fast path
		// leaves out.
		workflow.WithFastPath(false),
		workflow.WithSigning(false),
		workflow.WithDaprdOptions(0, daprd.WithSchedulerJobStreams(1)),
	)

	return []framework.Option{
		framework.WithProcesses(h.sched, h.proxy, hostsSrv, h.workflow),
	}
}

func (h *hostchange) Run(t *testing.T, ctx context.Context) {
	h.sched.WaitUntilRunning(t, ctx)
	h.workflow.WaitUntilRunning(t, ctx)

	var runs atomic.Int32
	actRelease := make(chan struct{})
	require.NoError(t, h.workflow.Registry().AddWorkflowN("wf", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.CallActivity("act").Await(nil)
	}))
	require.NoError(t, h.workflow.Registry().AddActivityN("act", func(ctx task.ActivityContext) (any, error) {
		runs.Add(1)
		select {
		case <-actRelease:
		case <-ctx.Context().Done():
		}
		return nil, nil
	}))

	cl := h.workflow.BackendClient(t, ctx)
	h.sched.WaitUntilSidecarsConnected(t, ctx, 1)

	// Scheduling returns once the first turn is saved, which waits for the
	// held call.
	const id = api.InstanceID("hostchange")
	scheduled := make(chan error, 1)
	go func() {
		_, err := cl.ScheduleNewWorkflow(ctx, "wf", api.WithInstanceID(id))
		scheduled <- err
	}()

	select {
	case <-h.held:
	case <-time.After(time.Second * 20):
		require.Fail(t, "timed out waiting for the activity's reminder to be created")
	}
	// The stored reminder has started the activity.
	assert.Eventually(t, func() bool { return runs.Load() == 1 }, time.Second*20, time.Millisecond*10)

	// The scheduler joins the list under its own address. The proxy, which
	// delivered the turn and holds its call, stays.
	h.hosts.set(h.proxy.Address(), h.sched.Address())
	h.sched.WaitUntilSidecarsConnected(t, ctx, 2)
	close(h.release)

	assert.False(t, h.canceled.Load(), "the host change canceled the workflow turn while it created the activity's reminder")
	select {
	case err := <-scheduled:
		require.NoError(t, err)
	case <-time.After(time.Second * 20):
		require.Fail(t, "timed out waiting for the workflow to be scheduled")
	}

	// A turn that ran again has scheduled the activity again by now, and the
	// second run starts right away.
	assert.Never(t, func() bool { return runs.Load() > 1 }, time.Second*2, time.Millisecond*10,
		"the activity started a second time while its first run was in flight")

	close(actRelease)
	waitCtx, cancel := context.WithTimeout(ctx, time.Second*30)
	t.Cleanup(cancel)
	meta, err := cl.WaitForWorkflowCompletion(waitCtx, id)
	require.NoError(t, err)
	assert.Equal(t, "ORCHESTRATION_STATUS_COMPLETED", meta.GetRuntimeStatus().String())
	assert.Equal(t, int32(1), runs.Load())
}

// hostList serves WatchHosts with the addresses the test sets, and sends them
// again on every change.
type hostList struct {
	schedulerv1pb.UnimplementedSchedulerServer

	lock    sync.Mutex
	addrs   []string
	changed chan struct{}
}

func (l *hostList) set(addrs ...string) {
	l.lock.Lock()
	defer l.lock.Unlock()
	l.addrs = addrs
	close(l.changed)
	l.changed = make(chan struct{})
}

func (l *hostList) WatchHosts(_ *schedulerv1pb.WatchHostsRequest, stream schedulerv1pb.Scheduler_WatchHostsServer) error {
	for {
		l.lock.Lock()
		addrs, changed := l.addrs, l.changed
		l.lock.Unlock()

		resp := new(schedulerv1pb.WatchHostsResponse)
		for _, addr := range addrs {
			resp.Hosts = append(resp.Hosts, &schedulerv1pb.Host{Address: addr})
		}
		if err := stream.Send(resp); err != nil {
			return err
		}

		select {
		case <-changed:
		case <-stream.Context().Done():
			return nil
		}
	}
}
