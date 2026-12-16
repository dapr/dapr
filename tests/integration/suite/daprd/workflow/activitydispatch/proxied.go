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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/proto"

	rtv1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework/process"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler/cluster"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler/proxy"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
)

// proxiedSchedulers is the number of schedulers in a proxied cluster.
const proxiedSchedulers = 3

// proxied is a cluster of schedulers, each reached by the sidecars through
// its own proxy, which records the pull messages that pass it.
type proxied struct {
	schedulers *cluster.Cluster
	proxies    []*proxy.Proxy
	logs       []*pullLog

	lock sync.Mutex
	// grants is the scheduler index of each grant forwarded, in order.
	grants []int
}

// pullLog is what passed one scheduler's proxy: the latest demand, the
// grants, the deliveries and the results. While swallow is set, the proxy
// forwards each grant as a grant of nothing, so the sidecar holds a slot for
// a scheduler that never got it.
type pullLog struct {
	swallow   atomic.Bool
	swallowed atomic.Int64

	lock       sync.Mutex
	demand     *schedulerv1pb.PullDemand
	granted    uint32
	used       uint32
	returned   uint32
	deliveries []string
	pullIDs    map[uint64]bool
	results    []schedulerv1pb.WatchJobsRequestResultStatus
}

func newProxied(t *testing.T) *proxied {
	t.Helper()

	p := &proxied{schedulers: cluster.New(t, cluster.WithCount(proxiedSchedulers))}
	hosts := make(map[string]string, proxiedSchedulers)
	for i := range proxiedSchedulers {
		l := &pullLog{pullIDs: make(map[uint64]bool)}
		px := proxy.New(t, p.schedulers.SchedulerN(t, i),
			proxy.WithHostAddresses(hosts),
			proxy.WithWatchJobsRequestFn(func(req *schedulerv1pb.WatchJobsRequest) { p.request(i, l, req) }),
			proxy.WithWatchJobsResponseFn(l.response),
		)
		hosts[p.schedulers.SchedulerN(t, i).Address()] = px.Address()
		p.proxies = append(p.proxies, px)
		p.logs = append(p.logs, l)
	}
	return p
}

// processes are the schedulers, then their proxies.
func (p *proxied) processes() []process.Interface {
	procs := make([]process.Interface, 0, 1+len(p.proxies))
	procs = append(procs, p.schedulers)
	for _, px := range p.proxies {
		procs = append(procs, px)
	}
	return procs
}

func (p *proxied) request(i int, l *pullLog, req *schedulerv1pb.WatchJobsRequest) {
	if g := req.GetPullGrant(); g != nil {
		if l.swallow.Load() {
			l.swallowed.Add(int64(g.GetCount()))
			g.Count = 0
			return
		}
		l.lock.Lock()
		l.granted += g.GetCount()
		l.lock.Unlock()
		p.lock.Lock()
		for range g.GetCount() {
			p.grants = append(p.grants, i)
		}
		p.lock.Unlock()
		return
	}
	// Only the results of pull deliveries: the stream also carries those of
	// the workflow's other reminders.
	if r := req.GetResult(); r != nil {
		l.lock.Lock()
		if r.GetReminder() != nil || l.pullIDs[r.GetId()] {
			delete(l.pullIDs, r.GetId())
			l.results = append(l.results, r.GetStatus())
		}
		l.lock.Unlock()
	}
}

func (l *pullLog) response(resp *schedulerv1pb.WatchJobsResponse) {
	l.lock.Lock()
	defer l.lock.Unlock()
	if d := resp.GetPullDemand(); d != nil {
		l.demand = proto.Clone(d).(*schedulerv1pb.PullDemand)
		l.returned += d.GetReturned()
		return
	}
	if !resp.GetPull() {
		return
	}
	l.deliveries = append(l.deliveries, resp.GetMetadata().GetTarget().GetActor().GetId())
	l.pullIDs[resp.GetId()] = true
	if resp.GetGranted() {
		l.used++
	}
}

// pullLogState is a copy of a pullLog's counts.
type pullLogState struct {
	waiting    uint32
	level      schedulerv1pb.PriorityLevel
	granted    uint32
	used       uint32
	returned   uint32
	deliveries []string
	results    []schedulerv1pb.WatchJobsRequestResultStatus
}

func (l *pullLog) state() pullLogState {
	l.lock.Lock()
	defer l.lock.Unlock()
	return pullLogState{
		waiting:    l.demand.GetWaiting(),
		level:      l.demand.GetLevel(),
		granted:    l.granted,
		used:       l.used,
		returned:   l.returned,
		deliveries: append([]string(nil), l.deliveries...),
		results:    append([]schedulerv1pb.WatchJobsRequestResultStatus(nil), l.results...),
	}
}

// grantsSince returns the scheduler index of each grant after the first n.
func (p *proxied) grantsSince(n int) []int {
	p.lock.Lock()
	defer p.lock.Unlock()
	return append([]int(nil), p.grants[n:]...)
}

func (p *proxied) grantCount() int {
	p.lock.Lock()
	defer p.lock.Unlock()
	return len(p.grants)
}

// waitConnected waits until every daprd of wf holds a stream to every
// scheduler, through its proxy.
func (p *proxied) waitConnected(t *testing.T, ctx context.Context, wf *workflow.Workflow, daprds int) {
	t.Helper()
	addrs := make([]string, len(p.proxies))
	for i, px := range p.proxies {
		addrs[i] = px.Address()
	}
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		for i := range daprds {
			resp, err := wf.DaprN(i).GRPCClient(t, ctx).GetMetadata(ctx, new(rtv1pb.GetMetadataRequest))
			if assert.NoError(c, err) {
				assert.ElementsMatch(c, addrs, resp.GetScheduler().GetConnectedAddresses())
			}
		}
	}, time.Second*20, time.Millisecond*10)
}

// backlog sums the pull backlog gauge of actorType over every scheduler.
func (p *proxied) backlog(t *testing.T, ctx context.Context, actorType string) float64 {
	t.Helper()
	var sum float64
	for i := range p.logs {
		sum += p.schedulers.SchedulerN(t, i).Metrics(t, ctx).SumWithLabels("dapr_scheduler_pull_backlog", "actor_type:"+actorType)
	}
	return sum
}
