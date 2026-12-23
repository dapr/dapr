/*
Copyright 2024 The Dapr Authors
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

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/pkg/healthz"
	"github.com/dapr/dapr/pkg/modes"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/dapr/tests/integration/framework/binary"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/metrics"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/ports"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
)

type Scheduler struct {
	exec       *exec.Exec
	ports      *ports.Ports
	httpClient *http.Client

	clientLock sync.Mutex
	client     schedulerv1pb.SchedulerClient

	port        int
	healthzPort int
	metricsPort int

	namespace          string
	dataDir            string
	id                 string
	etcdInitialCluster string
	etcdClientPort     int
	etcdSpaceQuota     *string
	sentry             *sentry.Sentry

	embed    bool
	userpass bool

	runOnce sync.Once
	fopts   []Option
}

func New(t *testing.T, fopts ...Option) *Scheduler {
	t.Helper()

	uid, err := uuid.NewUUID()
	require.NoError(t, err)

	uids := uid.String() + "-0"

	fp := ports.Reserve(t, 5)

	opts := options{
		logLevel:                 "debug",
		id:                       uids,
		port:                     fp.Port(t),
		healthzPort:              fp.Port(t),
		metricsPort:              fp.Port(t),
		etcdClientPort:           fp.Port(t),
		namespace:                "default",
		etcdBackendBatchInterval: "100ms",
		workers:                  new(uint32(128)),
	}

	for _, fopt := range fopts {
		fopt(&opts)
	}

	var dataDir string
	if opts.dataDir != nil {
		dataDir = *opts.dataDir
	} else {
		dataDir = t.TempDir()
		require.NoError(t, os.Chmod(dataDir, 0o700))
	}

	args := []string{
		"--log-level=" + opts.logLevel,
		"--id=" + opts.id,
		"--port=" + strconv.Itoa(opts.port),
		"--healthz-port=" + strconv.Itoa(opts.healthzPort),
		"--healthz-listen-address=127.0.0.1",
		"--metrics-port=" + strconv.Itoa(opts.metricsPort),
		"--etcd-data-dir=" + dataDir,
		"--etcd-client-port=" + strconv.Itoa(opts.etcdClientPort),
		"--listen-address=127.0.0.1",
		"--identity-directory-write=" + filepath.Join(t.TempDir(), "tls"),
		"--etcd-backend-batch-interval=" + opts.etcdBackendBatchInterval,
	}

	if opts.sentry != nil {
		taFile := opts.sentry.TrustAnchorsFile(t)
		args = append(args,
			"--tls-enabled=true",
			"--sentry-address="+opts.sentry.Address(),
			"--trust-anchors-file="+taFile,
			"--trust-domain="+opts.sentry.TrustDomain(t),
		)
	}

	if opts.etcdInitialCluster == nil {
		if opts.sentry == nil {
			opts.etcdInitialCluster = new(opts.id + "=http://127.0.0.1:" + strconv.Itoa(fp.Port(t)))
		} else {
			opts.etcdInitialCluster = new(opts.id + "=https://127.0.0.1:" + strconv.Itoa(fp.Port(t)))
		}
	}

	args = append(args, "--etcd-initial-cluster="+*opts.etcdInitialCluster)

	if opts.kubeconfig != nil {
		args = append(args, "--kubeconfig="+*opts.kubeconfig)
	}
	if opts.mode != nil {
		args = append(args, "--mode="+*opts.mode)
	}
	if opts.overrideBroadcastHostPort != nil {
		args = append(args, "--override-broadcast-host-port="+*opts.overrideBroadcastHostPort)
	}

	if opts.embed != nil {
		args = append(args, "--etcd-embed="+strconv.FormatBool(*opts.embed))
	}
	if opts.placementEnabled != nil {
		args = append(args, "--placement-enabled="+strconv.FormatBool(*opts.placementEnabled))
	}
	if opts.placementDisseminateTimeout != nil {
		args = append(args, "--placement-disseminate-timeout="+opts.placementDisseminateTimeout.String())
	}
	if opts.placementDisseminateCoalesceWindow != nil {
		args = append(args, "--placement-disseminate-coalesce-window="+opts.placementDisseminateCoalesceWindow.String())
	}
	if opts.clientEndpoints != nil {
		args = append(args, `--etcd-client-endpoints=`+strings.Join(*opts.clientEndpoints, ","))
	}

	if opts.clientUsername != nil {
		args = append(args, "--etcd-client-username="+*opts.clientUsername)
	}
	if opts.clientPassword != nil {
		args = append(args, "--etcd-client-password="+*opts.clientPassword)
	}

	if opts.workers != nil {
		args = append(args, fmt.Sprintf("--workers=%d", *opts.workers))
	}

	if opts.etcdSpaceQuota != nil {
		args = append(args, "--etcd-space-quota="+*opts.etcdSpaceQuota)
	}

	return &Scheduler{
		exec: exec.New(t, binary.EnvValue("scheduler"), args,
			append(opts.execOpts, exec.WithEnvVars(t,
				"NAMESPACE", opts.namespace,
			))...,
		),
		ports:              fp,
		httpClient:         client.HTTP(t),
		id:                 opts.id,
		port:               opts.port,
		healthzPort:        opts.healthzPort,
		metricsPort:        opts.metricsPort,
		etcdInitialCluster: *opts.etcdInitialCluster,
		etcdClientPort:     opts.etcdClientPort,
		etcdSpaceQuota:     opts.etcdSpaceQuota,
		dataDir:            dataDir,
		sentry:             opts.sentry,
		namespace:          opts.namespace,
		userpass:           opts.clientUsername != nil && opts.clientPassword != nil,
		embed:              opts.embed == nil || *opts.embed,
		fopts:              fopts,
	}
}

// Clone returns a new, not yet running, Scheduler with the same options,
// identity, ports, initial cluster and data dir, with opts applied on top.
func (s *Scheduler) Clone(t *testing.T, opts ...Option) *Scheduler {
	t.Helper()
	return New(t, slices.Concat(s.fopts, []Option{
		WithID(s.id),
		WithPort(s.port),
		WithHealthzPort(s.healthzPort),
		WithMetricsPort(s.metricsPort),
		WithEtcdClientPort(s.etcdClientPort),
		WithInitialCluster(s.etcdInitialCluster),
		WithDataDir(s.dataDir),
	}, opts)...)
}

func (s *Scheduler) Run(t *testing.T, ctx context.Context) {
	s.runOnce.Do(func() {
		s.ports.Free(t)
		s.exec.Run(t, ctx)
	})
}

func (s *Scheduler) Cleanup(t *testing.T) {
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
	s.exec.Cleanup(t)
}

func (s *Scheduler) Kill(t *testing.T) {
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
	s.exec.Kill(t)
}

func (s *Scheduler) Restart(t *testing.T, ctx context.Context) {
	t.Helper()
	clone := s.exec.Clone(t)
	s.Kill(t)
	s.exec = clone
	s.exec.Run(t, ctx)
}

func (s *Scheduler) RestartGraceful(t *testing.T, ctx context.Context) {
	t.Helper()
	clone := s.exec.Clone(t)
	s.Cleanup(t)
	s.exec = clone
	s.exec.Run(t, ctx)
}

func (s *Scheduler) WaitUntilRunning(t *testing.T, ctx context.Context) {
	client := client.HTTP(t)

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/healthz", s.healthzPort), nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		if !assert.NoError(c, err) {
			return
		}
		body, err := io.ReadAll(resp.Body)
		assert.NoError(c, err)
		assert.Equal(c, http.StatusOK, resp.StatusCode, string(body))
		assert.NoError(c, resp.Body.Close())
	}, time.Second*20, 10*time.Millisecond)

	if s.embed && !s.userpass {
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			resp, err := s.ETCDClient(t, ctx).Get(ctx, "dapr/leadership/"+s.id)
			if assert.NoError(c, err) {
				assert.Len(c, resp.Kvs, 1)
			}
		}, 20*time.Second, 10*time.Millisecond)
	}
}

func (s *Scheduler) WaitUntilLeadership(t *testing.T, ctx context.Context, leaders int) {
	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		resp, err := s.ETCDClient(t, ctx).Get(ctx, "dapr/leadership", clientv3.WithPrefix())
		if assert.NoError(col, err) {
			assert.Len(col, resp.Kvs, leaders)
		}
	}, 10*time.Second, 10*time.Millisecond)
}

// WaitUntilSidecarsConnected blocks until the scheduler has exactly `want`
// sidecar stream connections and that count has remained stable across 20
// consecutive polls (~1s). This catches the startup window where daprd's
// WatchHosts stream can trigger a short disconnect/reconnect cycle of all
// scheduler job streams, during which a newly-scheduled job can be delivered
// to streams that are about to disconnect as well as their replacements.
func (s *Scheduler) WaitUntilSidecarsConnected(t *testing.T, ctx context.Context, want int) {
	t.Helper()

	const stableObservations = 20
	var consecutive int
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		got := int(s.Metrics(c, ctx).All()["dapr_scheduler_sidecars_connected"])
		if got != want {
			consecutive = 0
			assert.Equal(c, want, got)
			return
		}
		consecutive++
		assert.GreaterOrEqual(c, consecutive, stableObservations)
	}, 20*time.Second, 50*time.Millisecond)
}

// WaitUntilStreamsConnected blocks until the scheduler has want WatchJobs
// streams in its pool. For tests that open the streams themselves, which do
// not reconnect the way daprd does, so the count need not hold.
func (s *Scheduler) WaitUntilStreamsConnected(t *testing.T, ctx context.Context, want int) {
	t.Helper()

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, want, int(s.Metrics(c, ctx).All()["dapr_scheduler_sidecars_connected"]))
	}, 20*time.Second, 50*time.Millisecond)
}

// WaitUntilHosts waits until the scheduler's host list has n schedulers. It
// sends a new list only once its cron engine has restarted for them and its
// connection pool has been told.
func (s *Scheduler) WaitUntilHosts(t *testing.T, ctx context.Context, n int) {
	t.Helper()

	client := s.Client(t, ctx)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		sctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := client.WatchHosts(sctx, new(schedulerv1pb.WatchHostsRequest))
		if !assert.NoError(c, err) {
			return
		}
		resp, err := stream.Recv()
		if assert.NoError(c, err) {
			assert.Len(c, resp.GetHosts(), n)
		}
	}, 10*time.Second, 10*time.Millisecond)
}

// WaitUntilPullInflight waits until the scheduler has want activities
// delivered by pull dispatch and not yet resolved. A delivery on the regular
// path is never counted.
func (s *Scheduler) WaitUntilPullInflight(t *testing.T, ctx context.Context, want float64, labels ...string) {
	t.Helper()

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, want, s.Metrics(c, ctx).SumWithLabels(
			"dapr_scheduler_workflow_activity_inflight", labels...), 0)
	}, 20*time.Second, 10*time.Millisecond)
}

func (s *Scheduler) ID() string {
	return s.id
}

func (s *Scheduler) Port() int {
	return s.port
}

func (s *Scheduler) Address() string {
	return "127.0.0.1:" + strconv.Itoa(s.port)
}

func (s *Scheduler) HealthzPort() int {
	return s.healthzPort
}

func (s *Scheduler) MetricsPort() int {
	return s.metricsPort
}

func (s *Scheduler) InitialCluster() string {
	return s.etcdInitialCluster
}

func (s *Scheduler) EtcdClientPort() int {
	return s.etcdClientPort
}

func (s *Scheduler) DataDir() string {
	return s.dataDir
}

// Client returns a cached client so pollers can call it from assertion
// goroutines: only the first call, on the test goroutine, dials and
// registers cleanup.
func (s *Scheduler) Client(t *testing.T, ctx context.Context) schedulerv1pb.SchedulerClient {
	t.Helper()

	s.clientLock.Lock()
	defer s.clientLock.Unlock()
	if s.client != nil {
		return s.client
	}

	//nolint:staticcheck
	conn, err := grpc.DialContext(ctx, s.Address(),
		grpc.WithDefaultCallOptions(grpc.MaxCallSendMsgSize(math.MaxInt32), grpc.MaxCallRecvMsgSize(math.MaxInt32)),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(), grpc.WithReturnConnectionError(),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		s.clientLock.Lock()
		s.client = nil
		s.clientLock.Unlock()
		require.NoError(t, conn.Close())
	})

	s.client = schedulerv1pb.NewSchedulerClient(conn)
	return s.client
}

func (s *Scheduler) ClientMTLS(t *testing.T, ctx context.Context, appID string) schedulerv1pb.SchedulerClient {
	t.Helper()
	return s.clientMTLS(t, ctx, nil, appID)
}

func (s *Scheduler) ClientMTLSNS(t *testing.T, ctx context.Context, ns, appID string) schedulerv1pb.SchedulerClient {
	t.Helper()
	return s.clientMTLS(t, ctx, &ns, appID)
}

func (s *Scheduler) clientMTLS(t *testing.T, ctx context.Context, ns *string, appID string) schedulerv1pb.SchedulerClient {
	t.Helper()

	require.NotNil(t, s.sentry)

	sech := s.security(t, ctx, ns, appID)

	id, err := spiffeid.FromSegments(sech.ControlPlaneTrustDomain(), "ns", s.namespace, "dapr-scheduler")
	require.NoError(t, err)

	//nolint:staticcheck
	conn, err := grpc.DialContext(ctx, s.Address(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32), grpc.MaxCallSendMsgSize(math.MaxInt32)),
		sech.GRPCDialOptionMTLS(id),
		grpc.WithBlock(),
		grpc.WithReturnConnectionError(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	return schedulerv1pb.NewSchedulerClient(conn)
}

func (s *Scheduler) ipPort(port int) string {
	return "127.0.0.1:" + strconv.Itoa(port)
}

func (s *Scheduler) security(t *testing.T, ctx context.Context, ns *string, appID string) security.Handler {
	t.Helper()

	sec, err := security.New(ctx, security.Options{
		SentryAddress:            "localhost:" + strconv.Itoa(s.sentry.Port()),
		ControlPlaneTrustDomain:  s.sentry.TrustDomain(t),
		ControlPlaneNamespace:    s.sentry.Namespace(),
		TrustAnchorsFile:         new(s.sentry.TrustAnchorsFile(t)),
		AppID:                    appID,
		Mode:                     modes.StandaloneMode,
		MTLSEnabled:              true,
		Healthz:                  healthz.New(),
		OverrideRequestNamespace: ns,
	})
	require.NoError(t, err)

	errCh := make(chan error)
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		errCh <- sec.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-errCh)
	})

	sech, err := sec.Handler(ctx)
	require.NoError(t, err)

	return sech
}

func (s *Scheduler) MetricsAddress() string {
	return s.ipPort(s.MetricsPort())
}

// Metrics returns a subset of metrics scraped from the metrics endpoint
func (s *Scheduler) Metrics(t assert.TestingT, ctx context.Context) *metrics.Metrics {
	return metrics.New(t, ctx, s.httpClient, fmt.Sprintf("http://%s/metrics", s.MetricsAddress()))
}

// ScalingMetrics returns the metrics scraped from the scaling metrics
// endpoint.
func (s *Scheduler) ScalingMetrics(t assert.TestingT, ctx context.Context) *metrics.Metrics {
	return metrics.New(t, ctx, s.httpClient, fmt.Sprintf("http://%s/metrics/scaling", s.MetricsAddress()))
}

// ScalingGauges returns the in-flight and undeliverable job gauges for an
// app from the scaling metrics endpoint, and fails if the endpoint serves
// anything else.
func (s *Scheduler) ScalingGauges(t assert.TestingT, ctx context.Context, namespace, appID string) (inFlight, undeliverable float64) {
	const (
		inFlightMetric      = "dapr_scheduler_inflight_jobs"
		undeliverableMetric = "dapr_scheduler_undeliverable_jobs"
	)

	all := s.ScalingMetrics(t, ctx).All()
	for name := range all {
		metric, _, _ := strings.Cut(name, "|")
		assert.Contains(t, []string{inFlightMetric, undeliverableMetric}, metric)
	}
	labels := "|app_id:" + appID + "|namespace:" + namespace
	return all[inFlightMetric+labels], all[undeliverableMetric+labels]
}

func (s *Scheduler) MetricsWithLabels(t *testing.T, ctx context.Context) *metrics.MetricsWithLabels {
	return metrics.NewWithLabels(t, ctx, s.httpClient, fmt.Sprintf("http://%s/metrics", s.MetricsAddress()))
}

func (s *Scheduler) ETCDClient(t *testing.T, ctx context.Context) *clientv3.Client {
	t.Helper()

	client, err := clientv3.New(client.WithEtcdLogger(t, clientv3.Config{
		Endpoints:   []string{"127.0.0.1:" + strconv.Itoa(s.EtcdClientPort())},
		DialTimeout: 5 * time.Second,
		Context:     ctx,
	}))
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, client.Close())
	})

	return client
}

func (s *Scheduler) EtcdJobs(t *testing.T, ctx context.Context) []*mvccpb.KeyValue {
	t.Helper()
	resp, err := s.ETCDClient(t, ctx).Get(ctx, "dapr/jobs", clientv3.WithPrefix())
	require.NoError(t, err)
	return resp.Kvs
}

func (s *Scheduler) WatchJobs(t *testing.T, ctx context.Context, initial *schedulerv1pb.WatchJobsRequestInitial, respStatus *atomic.Value) <-chan string {
	t.Helper()

	watchErr := make(chan error)
	t.Cleanup(func() {
		select {
		case err := <-watchErr:
			require.NoError(t, err)
		case <-time.After(time.Second * 5):
			assert.Fail(t, "failed to close watcher")
		}
	})

	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)

	watch, err := s.Client(t, ctx).WatchJobs(ctx)
	require.NoError(t, err)

	require.NoError(t, watch.Send(&schedulerv1pb.WatchJobsRequest{
		WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Initial{Initial: initial},
	}))

	ch := make(chan string)

	go func() {
		defer func() {
			watchErr <- watch.CloseSend()
		}()
		for {
			resp, err := watch.Recv()
			if cerr := status.Code(err); cerr == codes.Canceled || cerr == codes.DeadlineExceeded {
				return
			}
			if !assert.NoError(t, err) {
				return
			}
			err = watch.Send(&schedulerv1pb.WatchJobsRequest{
				WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Result{
					Result: &schedulerv1pb.WatchJobsRequestResult{
						Id:     resp.GetId(),
						Status: respStatus.Load().(schedulerv1pb.WatchJobsRequestResultStatus),
					},
				},
			})
			if !errors.Is(err, io.EOF) {
				assert.NoError(t, err)
			}
			select {
			case ch <- resp.GetName():
			case <-ctx.Done():
			}
		}
	}()

	return ch
}

func (s *Scheduler) WatchJobsSuccess(t *testing.T, ctx context.Context, initial *schedulerv1pb.WatchJobsRequestInitial) <-chan string {
	t.Helper()

	var status atomic.Value
	status.Store(schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
	return s.WatchJobs(t, ctx, initial, &status)
}

func (s *Scheduler) WatchJobsFailed(t *testing.T, ctx context.Context, initial *schedulerv1pb.WatchJobsRequestInitial) <-chan string {
	t.Helper()

	var status atomic.Value
	status.Store(schedulerv1pb.WatchJobsRequestResultStatus_FAILED)
	return s.WatchJobs(t, ctx, initial, &status)
}

func (s *Scheduler) JobNowJob(name, namespace, appID string) *schedulerv1pb.ScheduleJobRequest {
	return &schedulerv1pb.ScheduleJobRequest{
		Name: name,
		Job:  &schedulerv1pb.Job{DueTime: new(time.Now().Format(time.RFC3339))},
		Metadata: &schedulerv1pb.JobMetadata{
			Namespace: namespace, AppId: appID,
			Target: &schedulerv1pb.JobTargetMetadata{
				Type: new(schedulerv1pb.JobTargetMetadata_Job),
			},
		},
	}
}

func (s *Scheduler) JobNowActor(name, namespace, appID, actorType, actorID string) *schedulerv1pb.ScheduleJobRequest {
	return &schedulerv1pb.ScheduleJobRequest{
		Name: name,
		Job:  &schedulerv1pb.Job{DueTime: new(time.Now().Format(time.RFC3339))},
		Metadata: &schedulerv1pb.JobMetadata{
			Namespace: namespace, AppId: appID,
			Target: &schedulerv1pb.JobTargetMetadata{
				Type: &schedulerv1pb.JobTargetMetadata_Actor{
					Actor: &schedulerv1pb.TargetActorReminder{
						Type: actorType, Id: actorID,
					},
				},
			},
		},
	}
}

// JobNowPull is an actor reminder due now, flagged for pull dispatch.
func (s *Scheduler) JobNowPull(name, namespace, appID, actorType, actorID string) *schedulerv1pb.ScheduleJobRequest {
	req := s.JobNowActor(name, namespace, appID, actorType, actorID)
	req.Metadata.Pull = new(true)
	return req
}

func (s *Scheduler) ListJobJobs(t *testing.T, ctx context.Context, namespace, appID string) *schedulerv1pb.ListJobsResponse {
	t.Helper()
	resp, err := s.Client(t, ctx).ListJobs(ctx, &schedulerv1pb.ListJobsRequest{
		Metadata: &schedulerv1pb.JobMetadata{
			Namespace: namespace, AppId: appID,
			Target: &schedulerv1pb.JobTargetMetadata{
				Type: &schedulerv1pb.JobTargetMetadata_Job{
					Job: new(schedulerv1pb.TargetJob),
				},
			},
		},
	})
	require.NoError(t, err)
	return resp
}

func (s *Scheduler) ListJobActors(t *testing.T, ctx context.Context, namespace, appID, actorType, actorID string) *schedulerv1pb.ListJobsResponse {
	t.Helper()
	resp, err := s.Client(t, ctx).ListJobs(ctx, &schedulerv1pb.ListJobsRequest{
		Metadata: &schedulerv1pb.JobMetadata{
			Namespace: namespace, AppId: appID,
			Target: &schedulerv1pb.JobTargetMetadata{
				Type: &schedulerv1pb.JobTargetMetadata_Actor{
					Actor: &schedulerv1pb.TargetActorReminder{
						Type: actorType, Id: actorID,
					},
				},
			},
		},
	})
	require.NoError(t, err)
	return resp
}

// JobKeyCount returns the number of stored job keys containing substr.
func (s *Scheduler) JobKeyCount(t *testing.T, ctx context.Context, substr string) int {
	t.Helper()
	var n int
	for _, key := range s.ListAllKeys(t, ctx, "dapr/jobs") {
		if strings.Contains(key, substr) {
			n++
		}
	}
	return n
}

func (s *Scheduler) ListAllKeys(t *testing.T, ctx context.Context, prefix string) []string {
	t.Helper()

	// Bound by ctx: a dial that outlives the test panics the process.
	resp, err := client.Etcd(t, clientv3.Config{
		Endpoints:   []string{"127.0.0.1:" + strconv.Itoa(s.EtcdClientPort())},
		DialTimeout: 5 * time.Second,
		Context:     ctx,
	}).ListAllKeys(ctx, prefix)
	require.NoError(t, err)

	return resp
}

// JobKeysLookup returns a lookup of the stored job keys containing substr,
// for polls. It dials etcd once, here on the test goroutine, and a poll
// reports a failed lookup to its collector, which retries it.
func (s *Scheduler) JobKeysLookup(t *testing.T, ctx context.Context) func(c *assert.CollectT, substr string) []string {
	t.Helper()
	etcd := s.ETCDClient(t, ctx)
	return func(c *assert.CollectT, substr string) []string {
		resp, err := etcd.Get(ctx, "dapr/jobs", clientv3.WithPrefix(), clientv3.WithKeysOnly())
		if !assert.NoError(c, err) {
			return nil
		}
		var keys []string
		for _, kv := range resp.Kvs {
			if strings.Contains(string(kv.Key), substr) {
				keys = append(keys, string(kv.Key))
			}
		}
		return keys
	}
}

// WaitJobKeyCount polls the number of job keys containing substr until cond
// holds, failing after 20 seconds. It polls on the calling goroutine so the
// assertions inside JobKeyCount never run after the test has finished.
func (s *Scheduler) WaitJobKeyCount(t *testing.T, ctx context.Context, substr string, cond func(int) bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		n := s.JobKeyCount(t, ctx, substr)
		if cond(n) {
			return
		}
		if time.Now().After(deadline) {
			require.Failf(t, "job key count condition not met", "%d jobs containing %q", n, substr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
