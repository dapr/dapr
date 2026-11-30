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

package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework/listener"
	"github.com/dapr/dapr/tests/integration/framework/process/ports"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
)

// Method names used with ArmFailures. Using typed constants keeps tests
// from drifting if a method is renamed.
const (
	MethodScheduleJob        = "ScheduleJob"
	MethodDeleteJob          = "DeleteJob"
	MethodGetJob             = "GetJob"
	MethodListJobs           = "ListJobs"
	MethodDeleteByMetadata   = "DeleteByMetadata"
	MethodDeleteByNamePrefix = "DeleteByNamePrefix"
	MethodWatchHosts         = "WatchHosts"
	MethodWatchJobs          = "WatchJobs"
	MethodReportActorTypes   = "ReportActorTypes"
)

type Proxy struct {
	schedulerv1pb.UnimplementedSchedulerServer

	sched *scheduler.Scheduler

	port      int
	listener  net.Listener
	blackhole *listener.Blackhole
	grpcSrv   *grpc.Server
	upstream  *grpc.ClientConn
	client    schedulerv1pb.SchedulerClient

	// serverCreds and upstreamTLS are set by WithSentry to interpose on an
	// mTLS control plane; nil means plaintext on both legs.
	serverCreds credentials.TransportCredentials
	upstreamTLS *tls.Config

	runOnce  sync.Once
	done     chan struct{}
	serveErr chan error

	mu    sync.Mutex
	armed map[string]armConfig
	// watchJobs holds a channel per live WatchJobs stream, closed by
	// DropWatchJobs. Guarded by mu.
	watchJobs map[chan struct{}]struct{}
	failures  atomic.Int32

	partitioned atomic.Bool

	// respFn, when set, rewrites every WatchJobsResponse bound for the sidecar.
	respFn func(*schedulerv1pb.WatchJobsResponse)
	// reqFn, when set, sees every WatchJobsRequest a sidecar sends.
	reqFn func(*schedulerv1pb.WatchJobsRequest)
	// redirectFn, when set, sees every delivery the sidecar handed back with
	// REDIRECTED on the same stream.
	redirectFn func(*schedulerv1pb.WatchJobsResponse)
	// hostsFn, when set, rewrites every WatchHostsResponse bound for the
	// sidecar.
	hostsFn func(*schedulerv1pb.WatchHostsResponse)
	// watchHosts holds a channel per live WatchHosts stream, closed by
	// DropWatchHosts. Guarded by mu.
	watchHosts map[chan struct{}]struct{}
}

// armConfig captures the per-method failure injection state.
type armConfig struct {
	remaining int
	name      string
	code      codes.Code
	notify    chan struct{}
}

// New returns a proxy that wraps the given scheduler. Run blocks until the
// upstream is reachable, so the scheduler must precede the proxy in
// framework process ordering. daprd should be configured with
// daprd.WithSchedulerAddresses(proxy.Address()) instead of pointing at the
// scheduler directly.
func New(t *testing.T, sched *scheduler.Scheduler, fopts ...Option) *Proxy {
	t.Helper()
	lis := ports.Reserve(t, 1).Listener(t)
	tcp, ok := lis.Addr().(*net.TCPAddr)
	require.True(t, ok)
	bh := listener.NewBlackhole(lis)
	p := &Proxy{
		sched:     sched,
		port:      tcp.Port,
		listener:  bh,
		blackhole: bh,
		armed:     make(map[string]armConfig),
		done:      make(chan struct{}),
		serveErr:  make(chan error, 1),
	}
	for _, fopt := range fopts {
		fopt(p)
	}
	return p
}

// WithWatchJobsResponseFn calls fn on every WatchJobsResponse before it is
// forwarded to the sidecar, so a test can alter what the sidecar sees.
func WithWatchJobsResponseFn(fn func(*schedulerv1pb.WatchJobsResponse)) Option {
	return func(p *Proxy) { p.respFn = fn }
}

// WithWatchJobsRequestFn calls fn on every WatchJobsRequest before it is
// forwarded to the scheduler, so a test can observe or alter what a sidecar
// sends.
func WithWatchJobsRequestFn(fn func(*schedulerv1pb.WatchJobsRequest)) Option {
	return func(p *Proxy) { p.reqFn = fn }
}

// WithWatchJobsRedirectedFn calls fn with the delivery a sidecar handed back
// with REDIRECTED, so a test counting deliveries can leave out the ones the
// sidecar did not keep.
func WithWatchJobsRedirectedFn(fn func(*schedulerv1pb.WatchJobsResponse)) Option {
	return func(p *Proxy) { p.redirectFn = fn }
}

// WithWatchHostsResponseFn calls fn on every WatchHostsResponse before it is
// forwarded to the sidecar, so a test can alter the hosts the sidecar sees.
func WithWatchHostsResponseFn(fn func(*schedulerv1pb.WatchHostsResponse)) Option {
	return func(p *Proxy) { p.hostsFn = fn }
}

// waitReady blocks until conn is Ready, returning false if the connection is
// shut down or ctx expires first.
func waitReady(ctx context.Context, conn *grpc.ClientConn) bool {
	for {
		state := conn.GetState()
		switch state {
		case connectivity.Ready:
			return true
		case connectivity.Shutdown:
			return false
		case connectivity.Idle:
			conn.Connect()
		}
		if !conn.WaitForStateChange(ctx, state) {
			return false
		}
	}
}

func (p *Proxy) Run(t *testing.T, ctx context.Context) {
	p.runOnce.Do(func() {
		p.sched.WaitUntilRunning(t, ctx)

		upstreamCreds := insecure.NewCredentials()
		if p.upstreamTLS != nil {
			upstreamCreds = credentials.NewTLS(p.upstreamTLS.Clone())
		}
		conn, err := grpc.NewClient(p.sched.Address(),
			grpc.WithTransportCredentials(upstreamCreds),
		)
		require.NoError(t, err)
		if !waitReady(ctx, conn) {
			state := conn.GetState()
			// Cleanup is not yet registered when Run fails, so close here.
			cerr := conn.Close()
			require.Failf(t, "upstream scheduler connection never became ready",
				"address=%s state=%s ctx err=%v close err=%v",
				p.sched.Address(), state, ctx.Err(), cerr)
		}
		p.upstream = conn
		p.client = schedulerv1pb.NewSchedulerClient(conn)

		sopts := []grpc.ServerOption{
			grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
				MinTime:             time.Second * 5,
				PermitWithoutStream: true,
			}),
		}
		if p.serverCreds != nil {
			sopts = append(sopts, grpc.Creds(p.serverCreds))
		}
		p.grpcSrv = grpc.NewServer(sopts...)
		schedulerv1pb.RegisterSchedulerServer(p.grpcSrv, p)

		go func() {
			p.serveErr <- p.grpcSrv.Serve(p.listener)
			close(p.done)
		}()
	})
}

func (p *Proxy) Cleanup(t *testing.T) {
	if p.grpcSrv != nil {
		if p.partitioned.Load() {
			// A partitioned client never sees the GOAWAY.
			p.grpcSrv.Stop()
		} else {
			p.grpcSrv.GracefulStop()
		}
		<-p.done
		if err := <-p.serveErr; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			require.NoError(t, err)
		}
	}
	if p.listener != nil {
		// Close explicitly so the port is released even when Run never executed.
		_ = p.listener.Close()
	}
	if p.upstream != nil && !p.partitioned.Load() {
		require.NoError(t, p.upstream.Close())
	}
}

// Partition blackholes all daprd connections to this proxy and closes the
// upstream, so the scheduler evicts the hosts. It cannot be undone.
func (p *Proxy) Partition(t *testing.T) {
	t.Helper()
	p.partitioned.Store(true)
	p.blackhole.Enable()
	require.NoError(t, p.upstream.Close())
}

func (p *Proxy) Port() int        { return p.port }
func (p *Proxy) Address() string  { return "127.0.0.1:" + strconv.Itoa(p.port) }
func (p *Proxy) FailedCount() int { return int(p.failures.Load()) }

// ArmFailures arms the proxy to fail the next n requests to the given method
// with the supplied gRPC status code. n=0 disarms. If notify is non-nil it is
// closed the first time a matching call is failed.
//
// Choose the code with care: the daprd-side CreateReminderWithRetry
// transparently retries codes.Unavailable / codes.DeadlineExceeded with
// exponential backoff (up to a minute), so injecting those codes only stalls
// the call instead of surfacing the failure. Use codes.Internal / codes.Aborted
// or another non-transient code when the test wants the failure to propagate
// to the orchestrator's error path.
func (p *Proxy) ArmFailures(method string, n int, code codes.Code, notify chan struct{}) {
	p.ArmNamedFailures(method, "", n, code, notify)
}

// ArmNamedFailures is ArmFailures restricted to requests whose job name
// contains nameContains; requests for other jobs pass through untouched.
func (p *Proxy) ArmNamedFailures(method, nameContains string, n int, code codes.Code, notify chan struct{}) {
	p.mu.Lock()
	if n <= 0 {
		delete(p.armed, method)
	} else {
		p.armed[method] = armConfig{remaining: n, name: nameContains, code: code, notify: notify}
	}
	p.mu.Unlock()
}

func (p *Proxy) takeFailure(method, name string) (codes.Code, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cfg, ok := p.armed[method]
	if !ok || cfg.remaining <= 0 || !strings.Contains(name, cfg.name) {
		return 0, false
	}
	cfg.remaining--
	notify := cfg.notify
	cfg.notify = nil
	if cfg.remaining == 0 {
		delete(p.armed, method)
	} else {
		p.armed[method] = cfg
	}
	p.failures.Add(1)
	if notify != nil {
		close(notify)
	}
	return cfg.code, true
}

func injected(method string, code codes.Code) error {
	return status.Errorf(code, "proxy.Scheduler: injected failure for %s", method)
}

func (p *Proxy) ScheduleJob(ctx context.Context, req *schedulerv1pb.ScheduleJobRequest) (*schedulerv1pb.ScheduleJobResponse, error) {
	if code, ok := p.takeFailure(MethodScheduleJob, req.GetName()); ok {
		return nil, injected(MethodScheduleJob, code)
	}
	return p.client.ScheduleJob(ctx, req)
}

func (p *Proxy) DeleteJob(ctx context.Context, req *schedulerv1pb.DeleteJobRequest) (*schedulerv1pb.DeleteJobResponse, error) {
	if code, ok := p.takeFailure(MethodDeleteJob, req.GetName()); ok {
		return nil, injected(MethodDeleteJob, code)
	}
	return p.client.DeleteJob(ctx, req)
}

func (p *Proxy) GetJob(ctx context.Context, req *schedulerv1pb.GetJobRequest) (*schedulerv1pb.GetJobResponse, error) {
	if code, ok := p.takeFailure(MethodGetJob, req.GetName()); ok {
		return nil, injected(MethodGetJob, code)
	}
	return p.client.GetJob(ctx, req)
}

func (p *Proxy) ListJobs(ctx context.Context, req *schedulerv1pb.ListJobsRequest) (*schedulerv1pb.ListJobsResponse, error) {
	if code, ok := p.takeFailure(MethodListJobs, ""); ok {
		return nil, injected(MethodListJobs, code)
	}
	return p.client.ListJobs(ctx, req)
}

func (p *Proxy) DeleteByMetadata(ctx context.Context, req *schedulerv1pb.DeleteByMetadataRequest) (*schedulerv1pb.DeleteByMetadataResponse, error) {
	if code, ok := p.takeFailure(MethodDeleteByMetadata, ""); ok {
		return nil, injected(MethodDeleteByMetadata, code)
	}
	return p.client.DeleteByMetadata(ctx, req)
}

func (p *Proxy) DeleteByNamePrefix(ctx context.Context, req *schedulerv1pb.DeleteByNamePrefixRequest) (*schedulerv1pb.DeleteByNamePrefixResponse, error) {
	if code, ok := p.takeFailure(MethodDeleteByNamePrefix, ""); ok {
		return nil, injected(MethodDeleteByNamePrefix, code)
	}
	return p.client.DeleteByNamePrefix(ctx, req)
}

// WatchJobs bidirectionally forwards messages between the daprd-side stream
// and the upstream scheduler stream. When either direction errors we cancel
// the shared context to unblock the other goroutine and drain its error so
// no goroutine leaks.
func (p *Proxy) WatchJobs(stream schedulerv1pb.Scheduler_WatchJobsServer) error {
	if code, ok := p.takeFailure(MethodWatchJobs, ""); ok {
		return injected(MethodWatchJobs, code)
	}

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	dropped := make(chan struct{})
	p.mu.Lock()
	if p.watchJobs == nil {
		p.watchJobs = make(map[chan struct{}]struct{})
	}
	p.watchJobs[dropped] = struct{}{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.watchJobs, dropped)
		p.mu.Unlock()
	}()

	upstream, err := p.client.WatchJobs(ctx)
	if err != nil {
		return err
	}

	errCh := make(chan error, 2)

	// The deliveries on this stream by id, so a REDIRECTED result can be
	// matched to the delivery it hands back.
	var deliveredMu sync.Mutex
	delivered := make(map[uint64]*schedulerv1pb.WatchJobsResponse)

	go func() {
		for {
			msg, rerr := stream.Recv()
			if rerr != nil {
				errCh <- rerr
				return
			}
			if p.reqFn != nil {
				p.reqFn(msg)
			}
			if res := msg.GetResult(); res != nil && res.GetId() != 0 {
				deliveredMu.Lock()
				job := delivered[res.GetId()]
				delete(delivered, res.GetId())
				deliveredMu.Unlock()
				if p.redirectFn != nil && job != nil && res.GetStatus() == schedulerv1pb.WatchJobsRequestResultStatus_REDIRECTED {
					p.redirectFn(job)
				}
			}
			if serr := upstream.Send(msg); serr != nil {
				errCh <- serr
				return
			}
		}
	}()

	toClient := make(chan struct{})
	go func() {
		defer close(toClient)
		for {
			msg, rerr := upstream.Recv()
			if rerr != nil {
				errCh <- rerr
				return
			}
			if p.respFn != nil {
				p.respFn(msg)
			}
			if p.redirectFn != nil && msg.GetId() != 0 {
				deliveredMu.Lock()
				delivered[msg.GetId()] = msg
				deliveredMu.Unlock()
			}
			if serr := stream.Send(msg); serr != nil {
				errCh <- serr
				return
			}
		}
	}()

	var first error
	select {
	case first = <-errCh:
	case <-dropped:
		// Both legs end now. The leg sending to the client must stop before
		// the handler returns; the other ends when the handler does.
		cancel()
		<-toClient
		return status.Error(codes.Unavailable, "watch jobs stream dropped by proxy")
	}
	cancel()
	<-errCh
	if errors.Is(first, io.EOF) {
		return nil
	}
	return first
}

// DropWatchHosts ends every live WatchHosts stream through the proxy, so the
// sidecar opens a new one and receives the host list again.
func (p *Proxy) DropWatchHosts() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for ch := range p.watchHosts {
		close(ch)
	}
	clear(p.watchHosts)
}

// DropWatchJobs ends every live WatchJobs stream through the proxy on both
// legs, as a network blip would. Streams opened afterwards are proxied as
// usual.
func (p *Proxy) DropWatchJobs() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for ch := range p.watchJobs {
		close(ch)
	}
	clear(p.watchJobs)
}

func (p *Proxy) ReportActorTypes(stream schedulerv1pb.Scheduler_ReportActorTypesServer) error {
	if code, ok := p.takeFailure(MethodReportActorTypes, ""); ok {
		return injected(MethodReportActorTypes, code)
	}

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	upstream, err := p.client.ReportActorTypes(ctx)
	if err != nil {
		return err
	}

	errCh := make(chan error, 2)

	go func() {
		for {
			msg, rerr := stream.Recv()
			if rerr != nil {
				errCh <- rerr
				return
			}
			if serr := upstream.Send(msg); serr != nil {
				errCh <- serr
				return
			}
		}
	}()

	go func() {
		for {
			msg, rerr := upstream.Recv()
			if rerr != nil {
				errCh <- rerr
				return
			}
			if serr := stream.Send(msg); serr != nil {
				errCh <- serr
				return
			}
		}
	}()

	// Return without waiting on the other direction. The daprd side Recv only
	// unblocks once this handler returns, and daprd rarely sends.
	if first := <-errCh; !errors.Is(first, io.EOF) {
		return first
	}
	return nil
}

// WatchHosts forwards host updates from the upstream scheduler, rewriting
// every Host.Address so daprd reconnects to the proxy rather than to the
// real scheduler on every refresh. Without this rewrite daprd would bypass
// the proxy as soon as the first host list arrived.
func (p *Proxy) WatchHosts(req *schedulerv1pb.WatchHostsRequest, stream schedulerv1pb.Scheduler_WatchHostsServer) error {
	if code, ok := p.takeFailure(MethodWatchHosts, ""); ok {
		return injected(MethodWatchHosts, code)
	}

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	dropped := make(chan struct{})
	p.mu.Lock()
	if p.watchHosts == nil {
		p.watchHosts = make(map[chan struct{}]struct{})
	}
	p.watchHosts[dropped] = struct{}{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.watchHosts, dropped)
		p.mu.Unlock()
	}()
	go func() {
		select {
		case <-dropped:
			cancel()
		case <-ctx.Done():
		}
	}()

	upstream, err := p.client.WatchHosts(ctx, req)
	if err != nil {
		return err
	}

	for {
		msg, rerr := upstream.Recv()
		if rerr != nil {
			select {
			case <-dropped:
				return status.Error(codes.Unavailable, "watch hosts stream dropped by proxy")
			default:
			}
			if errors.Is(rerr, io.EOF) {
				return nil
			}
			return rerr
		}
		for _, h := range msg.GetHosts() {
			h.Address = p.Address()
		}
		if p.hostsFn != nil {
			p.hostsFn(msg)
		}
		if serr := stream.Send(msg); serr != nil {
			return serr
		}
	}
}
