/*
Copyright 2023 The Dapr Authors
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

package daprd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/dapr/dapr/pkg/healthz"
	"github.com/dapr/dapr/pkg/modes"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/dapr/tests/integration/framework/binary"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/metrics"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/ports"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
)

type Daprd struct {
	exec       *exec.Exec
	ports      *ports.Ports
	httpClient *http.Client

	appID            string
	namespace        string
	appProtocol      string
	appPort          *int
	grpcPort         int
	httpPort         int
	internalGRPCPort int
	publicPort       int
	metricsPort      int
	profilePort      int

	runOnce     sync.Once
	cleanupOnce sync.Once
}

func New(t *testing.T, fopts ...Option) *Daprd {
	t.Helper()

	uid, err := uuid.NewRandom()
	require.NoError(t, err)

	fp := ports.Reserve(t, 6)
	opts := options{
		appID:            uid.String(),
		appProtocol:      "http",
		grpcPort:         fp.Port(t),
		httpPort:         fp.Port(t),
		internalGRPCPort: fp.Port(t),
		publicPort:       fp.Port(t),
		metricsPort:      fp.Port(t),
		profilePort:      fp.Port(t),
		logLevel:         "debug",
		mode:             "standalone",
	}

	for _, fopt := range fopts {
		fopt(&opts)
	}

	if opts.mode == string(modes.StandaloneMode) {
		if f := nameResolutionConfig(t); f != "" {
			opts.configs = append([]string{f}, opts.configs...)
		}
	}

	dir := t.TempDir()
	for i, file := range opts.resourceFiles {
		require.NoError(t, os.WriteFile(filepath.Join(dir, strconv.Itoa(i)+".yaml"), []byte(file), 0o600))
	}

	if len(opts.features) > 0 {
		var sb strings.Builder
		sb.WriteString(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: featureconfig
spec:
  features:
`)
		for _, f := range slices.Compact(slices.Sorted(slices.Values(opts.features))) {
			sb.WriteString("  - name: " + f + "\n    enabled: true\n")
		}
		f := filepath.Join(t.TempDir(), "features.yaml")
		require.NoError(t, os.WriteFile(f, []byte(sb.String()), 0o600))
		opts.configs = append(opts.configs, f)
	}

	args := []string{
		"--log-level=" + opts.logLevel,
		"--app-id=" + opts.appID,
		"--app-protocol=" + opts.appProtocol,
		"--dapr-grpc-port=" + strconv.Itoa(opts.grpcPort),
		"--dapr-http-port=" + strconv.Itoa(opts.httpPort),
		"--dapr-internal-grpc-port=" + strconv.Itoa(opts.internalGRPCPort),
		"--dapr-internal-grpc-listen-address=127.0.0.1",
		"--dapr-listen-addresses=127.0.0.1",
		"--dapr-public-port=" + strconv.Itoa(opts.publicPort),
		"--dapr-public-listen-address=127.0.0.1",
		"--metrics-port=" + strconv.Itoa(opts.metricsPort),
		"--metrics-listen-address=127.0.0.1",
		"--profile-port=" + strconv.Itoa(opts.profilePort),
		"--enable-app-health-check=" + strconv.FormatBool(opts.appHealthCheck),
		"--app-health-probe-interval=" + strconv.Itoa(opts.appHealthProbeInterval),
		"--app-health-threshold=" + strconv.Itoa(opts.appHealthProbeThreshold),
		"--mode=" + opts.mode,
		"--enable-mtls=" + strconv.FormatBool(opts.enableMTLS),
		"--enable-api-logging=true",
		"--enable-profiling",
	}

	if opts.appPort != nil {
		args = append(args, "--app-port="+strconv.Itoa(*opts.appPort))
	}
	if opts.appMaxConcurrency != nil {
		args = append(args, "--app-max-concurrency="+strconv.Itoa(*opts.appMaxConcurrency))
	}
	if opts.appHealthCheckPath != "" {
		args = append(args, "--app-health-check-path="+opts.appHealthCheckPath)
	}
	if len(opts.resourceFiles) > 0 {
		args = append(args, "--resources-path="+dir)
	}
	for _, dir := range opts.resourceDirs {
		args = append(args, "--resources-path="+dir)
	}
	for _, c := range opts.configs {
		args = append(args, "--config="+c)
	}
	if len(opts.placementAddresses) > 0 {
		args = append(args, "--placement-host-address="+strings.Join(opts.placementAddresses, ","))
	}
	if len(opts.sentryAddress) > 0 {
		args = append(args, "--sentry-address="+opts.sentryAddress)
	}
	if len(opts.sentryRequestJwtAudiences) > 0 {
		args = append(args, "--sentry-request-jwt-audiences="+strings.Join(opts.sentryRequestJwtAudiences, ","))
	}
	if opts.workloadKeyAlgorithm != "" {
		args = append(args, "--workload-key-algorithm="+opts.workloadKeyAlgorithm)
	}
	if len(opts.controlPlaneAddress) > 0 {
		args = append(args, "--control-plane-address="+opts.controlPlaneAddress)
	}
	if opts.disableK8sSecretStore != nil {
		args = append(args, "--disable-builtin-k8s-secret-store="+strconv.FormatBool(*opts.disableK8sSecretStore))
	}
	if opts.gracefulShutdownSeconds != nil {
		args = append(args, "--dapr-graceful-shutdown-seconds="+strconv.Itoa(*opts.gracefulShutdownSeconds))
	}
	if opts.blockShutdownDuration != nil {
		args = append(args, "--dapr-block-shutdown-duration="+*opts.blockShutdownDuration)
	}
	if opts.actorsDisseminateTimeout != nil {
		args = append(args, "--actors-disseminate-timeout="+opts.actorsDisseminateTimeout.String())
	}
	if opts.placementStartupTimeout != nil {
		args = append(args, "--actors-placement-startup-timeout="+opts.placementStartupTimeout.String())
	}
	if opts.hotReloadReconcileInterval != nil {
		args = append(args, "--hot-reload-reconcile-interval="+opts.hotReloadReconcileInterval.String())
	}
	if opts.appBindingOptionsTimeout != nil {
		args = append(args, "--app-binding-options-timeout="+opts.appBindingOptionsTimeout.String())
	}
	if len(opts.schedulerAddresses) > 0 {
		args = append(args, "--scheduler-host-address="+strings.Join(opts.schedulerAddresses, ","))
	}
	if opts.schedulerJobStreams != nil {
		args = append(args, "--scheduler-job-streams="+strconv.FormatUint(uint64(*opts.schedulerJobStreams), 10))
	}
	if opts.controlPlaneTrustDomain != nil {
		args = append(args, "--control-plane-trust-domain="+*opts.controlPlaneTrustDomain)
	}
	if opts.maxBodySize != nil {
		args = append(args, "--max-body-size="+*opts.maxBodySize)
	}
	if opts.readBufferSize != nil {
		args = append(args, "--read-buffer-size="+*opts.readBufferSize)
	}
	if opts.allowedOrigins != nil {
		args = append(args, "--allowed-origins="+*opts.allowedOrigins)
	}
	if len(opts.disableInitEndpoints) > 0 {
		args = append(args, "--disable-init-endpoints="+strings.Join(opts.disableInitEndpoints, ","))
	}

	ns := "default"
	if opts.namespace != nil {
		ns = *opts.namespace
		opts.execOpts = append(opts.execOpts, exec.WithEnvVars(t, "NAMESPACE", *opts.namespace))
	}

	execPath := opts.execPath
	if execPath == "" {
		execPath = binary.EnvValue("daprd")
	}

	return &Daprd{
		exec:             exec.New(t, execPath, args, opts.execOpts...),
		ports:            fp,
		httpClient:       client.HTTPWithTimeout(t, 30*time.Second),
		appID:            opts.appID,
		namespace:        ns,
		appProtocol:      opts.appProtocol,
		appPort:          opts.appPort,
		grpcPort:         opts.grpcPort,
		httpPort:         opts.httpPort,
		internalGRPCPort: opts.internalGRPCPort,
		publicPort:       opts.publicPort,
		metricsPort:      opts.metricsPort,
		profilePort:      opts.profilePort,
	}
}

func (d *Daprd) Run(t *testing.T, ctx context.Context) {
	d.runOnce.Do(func() {
		d.ports.Free(t)
		d.exec.Run(t, ctx)
	})
}

func (d *Daprd) Cleanup(t *testing.T) {
	d.cleanupOnce.Do(func() {
		if d.httpClient != nil {
			d.httpClient.CloseIdleConnections()
		}
		d.exec.Cleanup(t)
	})
}

func (d *Daprd) WaitUntilTCPReady(t *testing.T, ctx context.Context) {
	assert.Eventually(t, func() bool {
		dialer := net.Dialer{Timeout: time.Second}
		net, err := dialer.DialContext(ctx, "tcp", d.HTTPAddress())
		if err != nil {
			return false
		}
		net.Close()
		return true
	}, 20*time.Second, 10*time.Millisecond)
}

// WaitUntilExit waits for daprd to exit on its own (e.g. via the shutdown
// API) and asserts the expected exit code via the framework. The HTTP port
// is polled; once dialing fails, the process has exited. Unlike Cleanup,
// no signal is sent to the process, which avoids racing with self-exit
// paths where signaling an already-reaped PID would fail.
func (d *Daprd) WaitUntilExit(t *testing.T, timeout time.Duration) {
	t.Helper()
	addr := d.HTTPAddress()
	assert.Eventuallyf(t, func() bool {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return true
		}
		conn.Close()
		return false
	}, timeout, 10*time.Millisecond, "daprd HTTP port %s remained open; process did not exit", addr)
	d.cleanupOnce.Do(func() {
		if d.httpClient != nil {
			d.httpClient.CloseIdleConnections()
		}
		d.exec.AwaitExit(t)
	})
}

func (d *Daprd) WaitUntilRunning(t *testing.T, ctx context.Context) {
	t.Helper()

	client := client.HTTP(t)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		cctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, fmt.Sprintf("http://%s/v1.0/healthz", d.HTTPAddress()), nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		if assert.NoError(c, err) {
			defer resp.Body.Close()
			assert.Equal(c, http.StatusNoContent, resp.StatusCode)
		}
	}, 30*time.Second, 10*time.Millisecond)
}

func (d *Daprd) WaitUntilAppHealth(t *testing.T, ctx context.Context) {
	switch d.appProtocol {
	case "http":
		client := client.HTTP(t)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s/v1.0/healthz", d.HTTPAddress()), nil)
		require.NoError(t, err)
		assert.Eventually(t, func() bool {
			resp, err := client.Do(req)
			if err != nil {
				return false
			}
			defer resp.Body.Close()
			return http.StatusNoContent == resp.StatusCode
		}, 20*time.Second, 10*time.Millisecond)

	case "grpc":
		assert.Eventually(t, func() bool {
			//nolint:staticcheck
			conn, err := grpc.Dial(d.AppAddress(t),
				grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithBlock())
			if conn != nil {
				defer conn.Close()
			}

			if err != nil {
				return false
			}
			in := emptypb.Empty{}
			out := rtv1.HealthCheckResponse{}
			err = conn.Invoke(ctx, "/dapr.proto.runtime.v1.AppCallbackHealthCheck/HealthCheck", &in, &out)
			return err == nil
		}, 20*time.Second, 10*time.Millisecond)
	}
}

func (d *Daprd) GRPCConn(t *testing.T, ctx context.Context) *grpc.ClientConn {
	//nolint:staticcheck
	conn, err := grpc.DialContext(ctx, d.GRPCAddress(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(math.MaxInt32),
			grpc.MaxCallSendMsgSize(math.MaxInt32),
		),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	return conn
}

func (d *Daprd) GRPCClient(t *testing.T, ctx context.Context) rtv1.DaprClient {
	return rtv1.NewDaprClient(d.GRPCConn(t, ctx))
}

// InternalGRPCClient returns a client for the daprd internal gRPC API, the
// one peer daprds use for actor calls. With sen set, the connection is mTLS
// with a Sentry-issued identity for appID in namespace, otherwise plaintext.
func (d *Daprd) InternalGRPCClient(t *testing.T, ctx context.Context, sen *sentry.Sentry, appID, namespace string) internalv1pb.ServiceInvocationClient {
	t.Helper()
	return internalv1pb.NewServiceInvocationClient(d.InternalGRPCConn(t, ctx, sen, appID, namespace))
}

// InternalGRPCConn returns a connection to the daprd internal gRPC server,
// with the identity InternalGRPCClient describes.
func (d *Daprd) InternalGRPCConn(t *testing.T, ctx context.Context, sen *sentry.Sentry, appID, namespace string) *grpc.ClientConn {
	t.Helper()

	dialOpt := grpc.WithTransportCredentials(insecure.NewCredentials())
	if sen != nil {
		sctx, cancel := context.WithCancel(ctx)
		sec, err := security.New(sctx, security.Options{
			SentryAddress:            sen.Address(),
			ControlPlaneTrustDomain:  sen.TrustDomain(t),
			ControlPlaneNamespace:    sen.Namespace(),
			TrustAnchors:             sen.CABundle().X509.TrustAnchors,
			AppID:                    appID,
			Mode:                     modes.StandaloneMode,
			MTLSEnabled:              true,
			Healthz:                  healthz.New(),
			OverrideRequestNamespace: &namespace,
		})
		require.NoError(t, err)

		errCh := make(chan error, 1)
		go func() { errCh <- sec.Run(sctx) }()
		t.Cleanup(func() {
			cancel()
			require.NoError(t, <-errCh)
		})

		sech, err := sec.Handler(sctx)
		require.NoError(t, err)
		dialOpt = sech.GRPCDialOptionMTLSUnknownTrustDomain(d.Namespace(), d.AppID())
	}

	conn, err := grpc.NewClient(d.InternalGRPCAddress(), dialOpt)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	return conn
}

func (d *Daprd) AppID() string {
	return d.appID
}

func (d *Daprd) Namespace() string {
	return d.namespace
}

func (d *Daprd) ipPort(port int) string {
	return "127.0.0.1:" + strconv.Itoa(port)
}

func (d *Daprd) AppPort(t *testing.T) int {
	t.Helper()
	require.NotNil(t, d.appPort, "no app port specified")
	return *d.appPort
}

func (d *Daprd) AppAddress(t *testing.T) string {
	return d.ipPort(d.AppPort(t))
}

func (d *Daprd) GRPCPort() int {
	return d.grpcPort
}

func (d *Daprd) GRPCAddress() string {
	return d.ipPort(d.GRPCPort())
}

func (d *Daprd) HTTPPort() int {
	return d.httpPort
}

func (d *Daprd) HTTPAddress() string {
	return d.ipPort(d.HTTPPort())
}

func (d *Daprd) InternalGRPCPort() int {
	return d.internalGRPCPort
}

func (d *Daprd) InternalGRPCAddress() string {
	return d.ipPort(d.InternalGRPCPort())
}

func (d *Daprd) PublicPort() int {
	return d.publicPort
}

func (d *Daprd) MetricsPort() int {
	return d.metricsPort
}

func (d *Daprd) MetricsAddress() string {
	return d.ipPort(d.MetricsPort())
}

func (d *Daprd) ProfilePort() int {
	return d.profilePort
}

// Metrics Returns a subset of metrics scraped from the metrics endpoint
func (d *Daprd) Metrics(t assert.TestingT, ctx context.Context) *metrics.Metrics {
	return metrics.New(t, ctx, d.httpClient, fmt.Sprintf("http://%s/metrics", d.MetricsAddress()))
}

func (d *Daprd) MetricResidentMemoryMi(t *testing.T, ctx context.Context) float64 {
	return d.Metrics(t, ctx).All()["process_resident_memory_bytes"] * 1e-6
}

func (d *Daprd) HTTPGet(t assert.TestingT, ctx context.Context, path string, expectedCode int) {
	d.httpxxx(t, ctx, http.MethodGet, path, nil, expectedCode)
}

func (d *Daprd) HTTPPost(t assert.TestingT, ctx context.Context, path string, body io.Reader, expectedCode int, headers ...string) {
	d.httpxxx(t, ctx, http.MethodPost, path, body, expectedCode, headers...)
}

func (d *Daprd) HTTPGet2xx(t assert.TestingT, ctx context.Context, path string) {
	d.httpxxx(t, ctx, http.MethodGet, path, nil, http.StatusOK)
}

func (d *Daprd) HTTPPost2xx(t assert.TestingT, ctx context.Context, path string, body io.Reader, headers ...string) {
	d.httpxxx(t, ctx, http.MethodPost, path, body, http.StatusOK, headers...)
}

func (d *Daprd) HTTPDelete2xx(t assert.TestingT, ctx context.Context, path string, body io.Reader, headers ...string) {
	d.httpxxx(t, ctx, http.MethodDelete, path, body, http.StatusOK, headers...)
}

func (d *Daprd) httpxxx(t assert.TestingT, ctx context.Context, method, path string, body io.Reader, expectedCode int, headers ...string) {
	assert.Zero(t, len(headers)%2, "headers must be key-value pairs")

	path = strings.TrimPrefix(path, "/")
	url := fmt.Sprintf("http://%s/%s", d.HTTPAddress(), path)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	//nolint:testifylint
	assert.NoError(t, err)

	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}

	resp, err := d.httpClient.Do(req)
	if assert.NoError(t, err) {
		b, err := io.ReadAll(resp.Body)
		assert.NoError(t, err)
		assert.NoError(t, resp.Body.Close())

		assert.GreaterOrEqual(t, resp.StatusCode, expectedCode, strconv.Itoa(expectedCode)+"status code expected: "+string(b))
		assert.Less(t, resp.StatusCode, expectedCode+100, strconv.Itoa(expectedCode)+"status code expected: "+string(b))
	}
}

func (d *Daprd) GetMetaRegisteredComponents(t assert.TestingT, ctx context.Context) []*rtv1.RegisteredComponents {
	return d.meta(t, ctx).RegisteredComponents
}

func (d *Daprd) GetMetaSubscriptions(t assert.TestingT, ctx context.Context) []MetadataResponsePubsubSubscription {
	return d.meta(t, ctx).Subscriptions
}

func (d *Daprd) GetMetaEnabledFeatures(t assert.TestingT, ctx context.Context) []string {
	return d.meta(t, ctx).EnabledFeatures
}

func (d *Daprd) GetMetaSubscriptionsWithType(t assert.TestingT, ctx context.Context, subType string) []MetadataResponsePubsubSubscription {
	subs := d.GetMetaSubscriptions(t, ctx)
	var filteredSubs []MetadataResponsePubsubSubscription
	for _, sub := range subs {
		if sub.Type == subType {
			filteredSubs = append(filteredSubs, sub)
		}
	}
	return filteredSubs
}

func (d *Daprd) GetMetaHTTPEndpoints(t assert.TestingT, ctx context.Context) []*rtv1.MetadataHTTPEndpoint {
	return d.meta(t, ctx).HTTPEndpoints
}

func (d *Daprd) GetMetaMCPServers(t assert.TestingT, ctx context.Context) []*rtv1.MetadataMCPServer {
	return d.meta(t, ctx).MCPServers
}

func (d *Daprd) GetMetaScheduler(t assert.TestingT, ctx context.Context) *rtv1.MetadataScheduler {
	return d.meta(t, ctx).Scheduler
}

// GetMetaActorRuntime returns the actor runtime the daprd reports, which it
// always includes. A failed read fails t and returns an empty one, not nil: a
// nil dereference in a poll's check goroutine crashes the test binary.
func (d *Daprd) GetMetaActorRuntime(t assert.TestingT, ctx context.Context) *MetadataActorRuntime {
	rt := d.meta(t, ctx).ActorRuntime
	if !assert.NotNil(t, rt, "daprd reported no actor runtime") {
		return new(MetadataActorRuntime)
	}
	return rt
}

// PlacementStatus returns the placement connection status the daprd reports,
// such as "placement: connected". A failed metadata read fails t and returns
// "".
func (d *Daprd) PlacementStatus(t assert.TestingT, ctx context.Context) string {
	return d.GetMetaActorRuntime(t, ctx).Placement
}

func (d *Daprd) GetMetaResiliencies(t assert.TestingT, ctx context.Context) []*rtv1.MetadataResiliency {
	return d.meta(t, ctx).Resiliencies
}

func (d *Daprd) GetMetaWorkflowAccessPolicies(t assert.TestingT, ctx context.Context) []*rtv1.MetadataWorkflowAccessPolicy {
	return d.meta(t, ctx).WorkflowAccessPolicies
}

func (d *Daprd) GetMetadata(t assert.TestingT, ctx context.Context) *Metadata {
	return d.meta(t, ctx)
}

// Metadata is a subset of metadataResponse defined in pkg/api/http/metadata.go:160
type Metadata struct {
	RegisteredComponents   []*rtv1.RegisteredComponents         `json:"components,omitempty"`
	Subscriptions          []MetadataResponsePubsubSubscription `json:"subscriptions,omitempty"`
	HTTPEndpoints          []*rtv1.MetadataHTTPEndpoint         `json:"httpEndpoints,omitempty"`
	MCPServers             []*rtv1.MetadataMCPServer            `json:"mcpServers,omitempty"`
	Scheduler              *rtv1.MetadataScheduler              `json:"scheduler,omitempty"`
	ActorRuntime           *MetadataActorRuntime                `json:"actorRuntime,omitempty"`
	Workflows              *MetadataWorkflows                   `json:"workflows"`
	WorkflowAccessPolicies []*rtv1.MetadataWorkflowAccessPolicy `json:"workflowAccessPolicies,omitempty"`
	Resiliencies           []*rtv1.MetadataResiliency           `json:"resiliencies,omitempty"`
	EnabledFeatures        []string                             `json:"enabledFeatures,omitempty"`
}

// MetadataResponsePubsubSubscription copied from pkg/api/http/metadata.go:172 to be able to use in integration tests until we move to Proto format
type MetadataResponsePubsubSubscription struct {
	PubsubName      string                                   `json:"pubsubname"`
	Topic           string                                   `json:"topic"`
	Metadata        map[string]string                        `json:"metadata,omitempty"`
	Rules           []MetadataResponsePubsubSubscriptionRule `json:"rules,omitempty"`
	DeadLetterTopic string                                   `json:"deadLetterTopic"`
	Type            string                                   `json:"type"`
}

type MetadataResponsePubsubSubscriptionRule struct {
	Match string `json:"match,omitempty"`
	Path  string `json:"path,omitempty"`
}

type MetadataActorRuntime struct {
	RuntimeStatus string                             `json:"runtimeStatus"`
	HostReady     bool                               `json:"hostReady"`
	Placement     string                             `json:"placement"`
	ActiveActors  []*MetadataActorRuntimeActiveActor `json:"activeActors"`
	StateStores   []*MetadataActorRuntimeStateStore  `json:"stateStores"`
}

type MetadataActorRuntimeStateStore struct {
	Name       string   `json:"name"`
	ActorTypes []string `json:"actorTypes"`
	Usable     bool     `json:"usable"`
	Error      string   `json:"error,omitempty"`
}

type MetadataWorkflows struct {
	ConnectedWorkers int `json:"connectedWorkers,omitempty"`
}

type MetadataActorRuntimeActiveActor struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

func (d *Daprd) meta(t assert.TestingT, ctx context.Context) *Metadata {
	url := fmt.Sprintf("http://%s/v1.0/metadata", d.HTTPAddress())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	//nolint:testifylint
	if !assert.NoError(t, err) {
		return new(Metadata)
	}

	var meta Metadata
	resp, err := d.httpClient.Do(req)
	if assert.NoError(t, err) {
		defer resp.Body.Close()
		assert.NoError(t, json.NewDecoder(resp.Body).Decode(&meta))
	}

	return &meta
}

func (d *Daprd) ActorInvokeURL(actorType, actorID, method string) string {
	return fmt.Sprintf("http://%s/v1.0/actors/%s/%s/method/%s", d.HTTPAddress(), actorType, actorID, method)
}

func (d *Daprd) ActorReminderURL(actorType, actorID, method string) string {
	return fmt.Sprintf("http://%s/v1.0/actors/%s/%s/reminders/%s", d.HTTPAddress(), actorType, actorID, method)
}

func (d *Daprd) ActorRemindersURL(actorType, actorID string) string {
	return fmt.Sprintf("http://%s/v1.0/actors/%s/%s/reminders", d.HTTPAddress(), actorType, actorID)
}

func (d *Daprd) ActorTimerURL(actorType, actorID, name string) string {
	return fmt.Sprintf("http://%s/v1.0/actors/%s/%s/timers/%s", d.HTTPAddress(), actorType, actorID, name)
}

// ActorStateGet returns the value stored under an actor state key. A key
// which is not set returns an empty string.
func (d *Daprd) ActorStateGet(t assert.TestingT, ctx context.Context, actorType, actorID, key string) string {
	url := fmt.Sprintf("http://%s/v1.0/actors/%s/%s/state/%s", d.HTTPAddress(), actorType, actorID, key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	//nolint:testifylint
	if !assert.NoError(t, err) {
		return ""
	}

	resp, err := d.httpClient.Do(req)
	//nolint:testifylint
	if !assert.NoError(t, err) {
		return ""
	}

	b, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.NoError(t, resp.Body.Close())

	if resp.StatusCode == http.StatusNoContent {
		return ""
	}
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(b))

	return string(b)
}

func (d *Daprd) ActorTimersURL(actorType, actorID string) string {
	return fmt.Sprintf("http://%s/v1.0/actors/%s/%s/timers", d.HTTPAddress(), actorType, actorID)
}

func (d *Daprd) Kill(t *testing.T) {
	t.Helper()
	d.exec.Kill(t)
}

func (d *Daprd) Restart(t *testing.T, ctx context.Context) {
	t.Helper()
	clone := d.exec.Clone(t)
	d.exec.Kill(t)
	d.exec = clone
	d.exec.Run(t, ctx)
}

// RestartGraceful is Restart with an interrupt and exit wait instead of a hard
// kill, for tests that need the shutdown path (actor HaltAll, drains) to run
// before the new process starts.
func (d *Daprd) RestartGraceful(t *testing.T, ctx context.Context) {
	t.Helper()
	clone := d.exec.Clone(t)
	d.exec.Cleanup(t)
	d.exec = clone
	d.exec.Run(t, ctx)
}

// ReplaceArg sets `--<flag>=<value>` on the daprd command line for the next
// Run/Restart, replacing any existing occurrence of that flag. Existing args
// remain in place, so this is safe to call between Kill and Restart.
func (d *Daprd) ReplaceArg(t *testing.T, flag, value string) {
	t.Helper()
	d.exec.ReplaceArg(t, flag, value)
}

func (d *Daprd) SignalHUP(t *testing.T) {
	t.Helper()
	d.exec.SignalHUP(t)
}

// ActiveActorCount returns the number of live actors of actorType reported by
// the actor runtime, and whether the type is hosted at all. A failed metadata
// read fails t and reports the type as not hosted.
func (d *Daprd) ActiveActorCount(t assert.TestingT, ctx context.Context, actorType string) (int, bool) {
	for _, a := range d.GetMetaActorRuntime(t, ctx).ActiveActors {
		if a.Type == actorType {
			return a.Count, true
		}
	}
	return 0, false
}

// WaitUntilActorTypeHosted blocks until the actor runtime reports actorType
// among its hosted types. A restarted daprd re-registers its actor types
// after it becomes healthy, so an invocation right after WaitUntilRunning can
// find the type unregistered.
func (d *Daprd) WaitUntilActorTypeHosted(t *testing.T, ctx context.Context, actorType string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, a := range d.GetMetaActorRuntime(c, ctx).ActiveActors {
			if a.Type == actorType {
				return
			}
		}
		assert.Fail(c, "actor type not hosted yet", actorType)
	}, time.Second*20, time.Millisecond*10)
}
