/*
Copyright 2021 The Dapr Authors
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

package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opencensus.io/stats/view"

	"github.com/dapr/dapr/pkg/acl"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator"
	configapi "github.com/dapr/dapr/pkg/apis/configuration/v1alpha1"
	resiliencyapi "github.com/dapr/dapr/pkg/apis/resiliency/v1alpha1"
	"github.com/dapr/dapr/pkg/config"
	env "github.com/dapr/dapr/pkg/config/env"
	configmodes "github.com/dapr/dapr/pkg/config/modes"
	"github.com/dapr/dapr/pkg/config/protocol"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	"github.com/dapr/dapr/pkg/healthz"
	"github.com/dapr/dapr/pkg/metrics"
	"github.com/dapr/dapr/pkg/modes"
	"github.com/dapr/dapr/pkg/operator/client"
	"github.com/dapr/dapr/pkg/ports"
	operatorV1 "github.com/dapr/dapr/pkg/proto/operator/v1"
	resiliencyConfig "github.com/dapr/dapr/pkg/resiliency"
	rterrors "github.com/dapr/dapr/pkg/runtime/errors"
	"github.com/dapr/dapr/pkg/runtime/registry"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/dapr/pkg/validation"
	"github.com/dapr/dapr/utils"
)

const (
	// DefaultDaprHTTPPort is the default http port for Dapr.
	DefaultDaprHTTPPort = 3500
	// DefaultDaprPublicPort is the default http port for Dapr.
	DefaultDaprPublicPort = 3501
	// DefaultDaprAPIGRPCPort is the default API gRPC port for Dapr.
	DefaultDaprAPIGRPCPort = 50001
	// DefaultProfilePort is the default port for profiling endpoints.
	DefaultProfilePort = 7777
	// DefaultMetricsPort is the default port for metrics endpoints.
	DefaultMetricsPort = 9090
	// internalGRPCStablePortStart is the lowest stable port picked for the
	// internal gRPC server when no port is configured.
	internalGRPCStablePortStart = 47300
	// DefaultMaxRequestBodySize is the default maximum body size in bytes for
	// the Dapr HTTP and gRPC servers: 16 MiB. A workflow's history must fit in
	// one gRPC message to its worker, so this value also limits the size of a
	// workflow's history.
	DefaultMaxRequestBodySize = 16 << 20
	// DefaultAPIListenAddress is which address to listen for the Dapr HTTP and GRPC APIs. Empty string is all addresses.
	DefaultAPIListenAddress = ""
	// DefaultReadBufferSize is the default option for the maximum header size in bytes for Dapr HTTP servers.
	// Equal to 4KB
	DefaultReadBufferSize = 4 << 10
	// DefaultGracefulShutdownDuration is the default option for the duration of the graceful shutdown.
	DefaultGracefulShutdownDuration = time.Second * 5
	// DefaultActorsDisseminationTimeout is the default daprd-side timeout
	// for a placement LOCK -> UPDATE -> UNLOCK round. Must be larger than
	// the placement service --disseminate-timeout (8s default) so that
	// daprd does not reset the stream before placement can finish a
	// legitimately slow round.
	DefaultActorsDisseminationTimeout = time.Second * 30

	DefaultActorsPlacementStartupTimeout = time.Second * 30
	// DefaultAppHealthCheckPath is the default path for HTTP health checks.
	DefaultAppHealthCheckPath = "/healthz"
	// DefaultChannelAddress is the default local network address that user application listen on.
	DefaultChannelAddress = "127.0.0.1"

	// DisableSubscribeInitEndpoint is the config value to disable subscribe endpoint.
	DisableSubscribeInitEndpoint = "subscribe"
	// DisableConfigInitEndpoint is the config value to disable config endpoint.
	DisableConfigInitEndpoint = "config"
)

// AllowedDisableInitEndpoints is the list of allowed init endpoints to disable.
var AllowedDisableInitEndpoints = []string{DisableSubscribeInitEndpoint, DisableConfigInitEndpoint}

// Config holds the Dapr Runtime configuration.
type Config struct {
	AppID                         string
	ControlPlaneAddress           string
	SentryAddress                 string
	AllowedOrigins                string
	EnableProfiling               bool
	AppMaxConcurrency             int
	EnableMTLS                    bool
	AppSSL                        bool
	MaxRequestSize                int // In bytes
	ResourcesPath                 []string
	ComponentsPath                string
	AppProtocol                   string
	EnableAPILogging              *bool
	DaprHTTPPort                  string
	DaprAPIGRPCPort               string
	ProfilePort                   string
	DaprInternalGRPCPort          string
	DaprInternalGRPCListenAddress string
	DaprPublicPort                string
	DaprPublicListenAddress       string
	ApplicationPort               string
	DaprGracefulShutdownSeconds   int
	// CloseGracefulShutdownSeconds extends only the time the runtime is
	// given to close its resources, such as draining pub/sub subscriptions,
	// when it is greater than DaprGracefulShutdownSeconds. Everything else,
	// like the workflow engine, keeps using DaprGracefulShutdownSeconds.
	CloseGracefulShutdownSeconds int
	DaprBlockShutdownDuration    *time.Duration
	// OnShutdownStart is called when the runtime begins closing its resources.
	OnShutdownStart               func()
	ActorsService                 string
	ActorsDisseminationTimeout    time.Duration
	ActorsPlacementStartupTimeout time.Duration
	RemindersService              string
	SchedulerAddress              []string
	SchedulerStreams              uint
	DaprAPIListenAddresses        string
	AppHealthProbeInterval        int
	AppHealthProbeTimeout         int
	AppHealthThreshold            int
	EnableAppHealthCheck          bool
	Mode                          string
	Config                        []string
	UnixDomainSocket              string
	ReadBufferSize                int // In bytes
	DisableBuiltinK8sSecretStore  bool
	AppHealthCheckPath            string
	AppChannelAddress             string
	Metrics                       metrics.Options
	Registry                      *registry.Options
	Security                      security.Handler
	Healthz                       healthz.Healthz
	WorkflowEventSink             orchestrator.EventSink
	DisableInitEndpoints          []string
	// DaprInternalGRPCListener, when set, returns a listener on the internal
	// gRPC port held by the process (see ReserveInternalGRPCPort).
	DaprInternalGRPCListener func() (net.Listener, error)
	// HotReloadReconcileInterval overrides the hot-reload backup reconcile
	// period. Zero uses the reconciler default (60s).
	HotReloadReconcileInterval time.Duration
	// AppBindingOptionsTimeout overrides the timeout for the subscription discovery
	// request sent to the app for input bindings (HTTP OPTIONS or gRPC ListInputBindings).
	// Non-positive values use config.DefaultAppBindingOptionsTimeout (3s).
	AppBindingOptionsTimeout time.Duration
}

type internalConfig struct {
	id                            string
	httpPort                      int
	publicPort                    *int
	publicListenAddress           string
	profilePort                   int
	enableProfiling               bool
	apiGRPCPort                   int
	internalGRPCPort              int
	internalGRPCListenAddress     string
	internalGRPCListener          func() (net.Listener, error)
	apiListenAddresses            []string
	appConnectionConfig           config.AppConnectionConfig
	mode                          modes.DaprMode
	actorsService                 string
	actorsDisseminationTimeout    time.Duration
	actorsPlacementStartupTimeout time.Duration
	remindersService              string
	schedulerAddress              []string
	schedulerStreams              uint
	allowedOrigins                string
	standalone                    configmodes.StandaloneConfig
	kubernetes                    configmodes.KubernetesConfig
	mTLSEnabled                   bool
	sentryServiceAddress          string
	unixDomainSocket              string
	maxRequestBodySize            int // In bytes
	readBufferSize                int // In bytes
	gracefulShutdownDuration      time.Duration
	closeGracefulShutdownDuration time.Duration
	blockShutdownDuration         *time.Duration
	onShutdownStart               func()
	enableAPILogging              *bool
	disableBuiltinK8sSecretStore  bool
	config                        []string
	registry                      *registry.Registry
	metricsExporter               metrics.Exporter
	healthz                       healthz.Healthz
	outboundHealthz               healthz.Healthz
	workflowEventSink             orchestrator.EventSink
	disableInitEndpoints          []string
	hotReloadReconcileInterval    time.Duration
	appBindingOptionsTimeout      time.Duration
}

func (i internalConfig) SchedulerEnabled() bool {
	for _, addr := range i.schedulerAddress {
		if len(strings.TrimSpace(strings.Trim(addr, `"'`))) > 0 {
			return true
		}
	}
	return false
}

// SchedulerPlacementEnabled reports whether the scheduler may serve this
// sidecar's actor placement. In Kubernetes the injector clears the actors
// service when actors are disabled, so a scheduler address alone must not
// enable actors there. Self hosted opts in with a scheduler address.
func (i internalConfig) SchedulerPlacementEnabled() bool {
	return i.SchedulerEnabled() &&
		(len(i.actorsService) > 0 || i.mode == modes.StandaloneMode)
}

// FromConfig creates a new Dapr Runtime from a configuration.
func FromConfig(ctx context.Context, cfg *Config) (*DaprRuntime, error) {
	intc, err := cfg.toInternal()
	if err != nil {
		return nil, err
	}

	// set environment variables
	// TODO - consider adding host address to runtime config and/or caching result in utils package
	host, err := utils.GetHostAddress()
	if err != nil {
		log.Warnf("failed to get host address, env variable %s will not be set", env.HostAddress)
	}

	variables := map[string]string{
		env.AppID:           intc.id,
		env.AppPort:         strconv.Itoa(intc.appConnectionConfig.Port),
		env.HostAddress:     host,
		env.DaprPort:        strconv.Itoa(intc.internalGRPCPort),
		env.DaprGRPCPort:    strconv.Itoa(intc.apiGRPCPort),
		env.DaprHTTPPort:    strconv.Itoa(intc.httpPort),
		env.DaprMetricsPort: cfg.Metrics.Port,
		env.DaprProfilePort: strconv.Itoa(intc.profilePort),
	}

	if err = utils.SetEnvVariables(variables); err != nil {
		return nil, err
	}

	// Config and resiliency need the operator client
	var operatorClient operatorV1.OperatorClient

	if intc.mode == modes.KubernetesMode {
		log.Info("Initializing the operator client")

		client, conn, clientErr := client.GetOperatorClient(ctx, cfg.ControlPlaneAddress, cfg.Security)
		if clientErr != nil {
			return nil, clientErr
		}
		defer conn.Close()

		operatorClient = client
	}

	namespace := os.Getenv("NAMESPACE")

	var (
		globalConfig      *config.Configuration
		configAPIResource *configapi.Configuration
		configErr         error
	)

	if len(intc.config) > 0 {
		switch intc.mode {
		case modes.KubernetesMode:
			if len(intc.config) > 1 {
				// We are not returning an error here because in Kubernetes mode, the injector itself doesn't allow multiple configuration flags to be added, so this should never happen in normal environments
				log.Warnf("Multiple configurations are not supported in Kubernetes mode; only the first one will be loaded")
			}

			log.Debug("Loading Kubernetes config resource: " + intc.config[0])
			globalConfig, configAPIResource, configErr = config.LoadKubernetesConfiguration(intc.config[0], namespace, operatorClient)
		case modes.StandaloneMode:
			log.Debug("Loading config from file(s): " + strings.Join(intc.config, ", "))
			globalConfig, configErr = config.LoadStandaloneConfiguration(intc.config...)
		}
	}

	if configErr != nil {
		return nil, fmt.Errorf("error loading configuration: %s", configErr)
	}

	if globalConfig == nil {
		log.Info("loading default configuration")

		globalConfig = config.LoadDefaultConfiguration()
	}

	err = config.SetTracingSpecFromEnv(globalConfig)
	if err != nil {
		return nil, fmt.Errorf("error setting tracing spec from env: %s", err)
	}

	globalConfig.SetDefaultFeatures()

	globalConfig.LoadFeatures()

	if enabledFeatures := globalConfig.EnabledFeatures(); len(enabledFeatures) > 0 {
		log.Info("Enabled features: " + strings.Join(enabledFeatures, " "))
	}

	// Initialize metrics only if MetricSpec is enabled.
	metricsSpec := globalConfig.GetMetricsSpec()
	if metricsSpec.GetEnabled() {
		// We create or use a provided meter to avoid
		// using the default meter which relies on
		// global state which can be problematic in tests
		// or when decoupling the runtimes lifecycle from
		// the processes lifecycle.
		var meter view.Meter

		if cfg.Metrics.Meter == nil {
			log.Debug("Creating a new meter for metrics")

			meter = view.NewMeter() // Create a new meter if not provided
		} else {
			log.Debug("Using provided meter for metrics")

			meter = cfg.Metrics.Meter
		}

		err = diag.InitMetrics(meter, intc.id, namespace, metricsSpec)
		if err != nil {
			log.Error(rterrors.NewInit(rterrors.InitFailure, "metrics", err).Error())
		}
	}

	// Load Resiliency
	var resiliencyProvider *resiliencyConfig.Resiliency
	var resiliencyConfigs []*resiliencyapi.Resiliency
	switch intc.mode {
	case modes.KubernetesMode:
		resiliencyConfigs = resiliencyConfig.LoadKubernetesResiliency(log, intc.id, namespace, operatorClient)
		log.Debugf("Found %d resiliency configurations from Kubernetes", len(resiliencyConfigs))
		resiliencyProvider = resiliencyConfig.FromConfigurations(log, resiliencyConfigs...)
	case modes.StandaloneMode:
		if len(intc.standalone.ResourcesPath) > 0 {
			resiliencyConfigs = resiliencyConfig.LoadLocalResiliency(log, intc.id, intc.standalone.ResourcesPath...)
			log.Debugf("Found %d resiliency configurations in resources path", len(resiliencyConfigs))
			resiliencyProvider = resiliencyConfig.FromConfigurations(log, resiliencyConfigs...)
		} else {
			resiliencyProvider = resiliencyConfig.FromConfigurations(log)
		}
	}

	// Attach the workload's SPIFFE identity to the context of every component
	// operation. The resiliency runner is the common chokepoint for component
	// outbound/inbound calls, so injecting here reaches each building-block
	// component (state, pubsub, bindings, secrets, etc.) regardless of whether
	// the call originated from an API request or a background loop. Components
	// extract the X.509/JWT SVID source from the context to authenticate to
	// their backing infrastructure service.
	if resiliencyProvider != nil && cfg.Security != nil {
		resiliencyProvider.SetComponentContextDecorator(cfg.Security.WithSVIDContext)
	}

	accessControlList, err := acl.ParseAccessControlSpec(
		globalConfig.Spec.AccessControlSpec,
		intc.appConnectionConfig.Protocol.IsHTTP(),
	)
	if err != nil {
		return nil, err
	}

	// API logging can be enabled for this app or for every app, globally in the config
	if intc.enableAPILogging == nil {
		intc.enableAPILogging = new(globalConfig.GetAPILoggingSpec().Enabled)
	}

	return newDaprRuntime(ctx, cfg.Security, intc, globalConfig, accessControlList, resiliencyProvider, configAPIResource, resiliencyConfigs)
}

func (c *Config) toInternal() (*internalConfig, error) {
	intc := &internalConfig{
		id:                   c.AppID,
		mode:                 modes.DaprMode(c.Mode),
		config:               c.Config,
		sentryServiceAddress: c.SentryAddress,
		allowedOrigins:       c.AllowedOrigins,
		kubernetes: configmodes.KubernetesConfig{
			ControlPlaneAddress: c.ControlPlaneAddress,
		},
		standalone: configmodes.StandaloneConfig{
			ResourcesPath: c.ResourcesPath,
		},
		enableProfiling:              c.EnableProfiling,
		mTLSEnabled:                  c.EnableMTLS,
		disableBuiltinK8sSecretStore: c.DisableBuiltinK8sSecretStore,
		unixDomainSocket:             c.UnixDomainSocket,
		maxRequestBodySize:           c.MaxRequestSize,
		readBufferSize:               c.ReadBufferSize,
		enableAPILogging:             c.EnableAPILogging,
		appConnectionConfig: config.AppConnectionConfig{
			ChannelAddress:      c.AppChannelAddress,
			HealthCheckHTTPPath: c.AppHealthCheckPath,
			MaxConcurrency:      c.AppMaxConcurrency,
		},
		registry:                      registry.New(c.Registry),
		metricsExporter:               metrics.New(c.Metrics),
		blockShutdownDuration:         c.DaprBlockShutdownDuration,
		onShutdownStart:               c.OnShutdownStart,
		actorsService:                 c.ActorsService,
		actorsDisseminationTimeout:    c.ActorsDisseminationTimeout,
		actorsPlacementStartupTimeout: c.ActorsPlacementStartupTimeout,
		hotReloadReconcileInterval:    c.HotReloadReconcileInterval,
		appBindingOptionsTimeout:      c.AppBindingOptionsTimeout,
		remindersService:              c.RemindersService,
		schedulerAddress:              c.SchedulerAddress,
		schedulerStreams:              c.SchedulerStreams,
		publicListenAddress:           c.DaprPublicListenAddress,
		internalGRPCListenAddress:     c.DaprInternalGRPCListenAddress,
		internalGRPCListener:          c.DaprInternalGRPCListener,
		healthz:                       c.Healthz,
		outboundHealthz:               healthz.New(),
		workflowEventSink:             c.WorkflowEventSink,
	}

	if len(intc.standalone.ResourcesPath) == 0 && c.ComponentsPath != "" {
		intc.standalone.ResourcesPath = []string{c.ComponentsPath}
	}

	if intc.mode == modes.StandaloneMode {
		err := validation.ValidateSelfHostedAppID(intc.id)
		if err != nil {
			return nil, err
		}
	}

	var err error

	intc.httpPort, err = strconv.Atoi(c.DaprHTTPPort)
	if err != nil {
		return nil, fmt.Errorf("error parsing dapr-http-port flag: %w", err)
	}

	intc.apiGRPCPort, err = strconv.Atoi(c.DaprAPIGRPCPort)
	if err != nil {
		return nil, fmt.Errorf("error parsing dapr-grpc-port flag: %w", err)
	}

	intc.profilePort, err = strconv.Atoi(c.ProfilePort)
	if err != nil {
		return nil, fmt.Errorf("error parsing profile-port flag: %w", err)
	}

	intc.internalGRPCPort, err = resolveInternalGRPCPort(c.DaprInternalGRPCPort, intc.id)
	if err != nil {
		return nil, err
	}

	if c.DaprPublicPort != "" {
		var port int

		port, err = strconv.Atoi(c.DaprPublicPort)
		if err != nil {
			return nil, fmt.Errorf("error parsing dapr-public-port: %w", err)
		}

		intc.publicPort = &port
	}

	if c.ApplicationPort != "" {
		intc.appConnectionConfig.Port, err = strconv.Atoi(c.ApplicationPort)
		if err != nil {
			return nil, fmt.Errorf("error parsing app-port: %w", err)
		}
	}

	if intc.appConnectionConfig.Port == intc.httpPort {
		return nil, fmt.Errorf("the 'dapr-http-port' argument value %d conflicts with 'app-port'", intc.httpPort)
	}

	if intc.appConnectionConfig.Port == intc.apiGRPCPort {
		return nil, fmt.Errorf("the 'dapr-grpc-port' argument value %d conflicts with 'app-port'", intc.apiGRPCPort)
	}

	if intc.maxRequestBodySize == -1 {
		intc.maxRequestBodySize = DefaultMaxRequestBodySize
	}

	if intc.readBufferSize == -1 {
		intc.readBufferSize = DefaultReadBufferSize
	}

	if c.DaprGracefulShutdownSeconds < 0 {
		intc.gracefulShutdownDuration = DefaultGracefulShutdownDuration
	} else {
		intc.gracefulShutdownDuration = time.Duration(c.DaprGracefulShutdownSeconds) * time.Second
	}
	intc.closeGracefulShutdownDuration = max(
		intc.gracefulShutdownDuration,
		time.Duration(c.CloseGracefulShutdownSeconds)*time.Second,
	)

	if intc.actorsDisseminationTimeout <= 0 {
		intc.actorsDisseminationTimeout = DefaultActorsDisseminationTimeout
	}

	if intc.actorsPlacementStartupTimeout <= 0 {
		intc.actorsPlacementStartupTimeout = DefaultActorsPlacementStartupTimeout
	}

	if intc.appConnectionConfig.MaxConcurrency == -1 {
		intc.appConnectionConfig.MaxConcurrency = 0
	}

	switch p := strings.ToLower(c.AppProtocol); p {
	case string(protocol.GRPCSProtocol):
		intc.appConnectionConfig.Protocol = protocol.GRPCSProtocol
	case string(protocol.HTTPSProtocol):
		intc.appConnectionConfig.Protocol = protocol.HTTPSProtocol
	case string(protocol.H2CProtocol):
		intc.appConnectionConfig.Protocol = protocol.H2CProtocol
	case string(protocol.HTTPProtocol):
		// For backwards compatibility, when protocol is HTTP and --app-ssl is set, use "https"
		// TODO: Remove in a future Dapr version
		if c.AppSSL {
			log.Warn("The 'app-ssl' flag is deprecated; use 'app-protocol=https' instead")

			intc.appConnectionConfig.Protocol = protocol.HTTPSProtocol
		} else {
			intc.appConnectionConfig.Protocol = protocol.HTTPProtocol
		}
	case string(protocol.GRPCProtocol):
		// For backwards compatibility, when protocol is GRPC and --app-ssl is set, use "grpcs"
		// TODO: Remove in a future Dapr version
		if c.AppSSL {
			log.Warn("The 'app-ssl' flag is deprecated; use 'app-protocol=grpcs' instead")

			intc.appConnectionConfig.Protocol = protocol.GRPCSProtocol
		} else {
			intc.appConnectionConfig.Protocol = protocol.GRPCProtocol
		}
	case "":
		intc.appConnectionConfig.Protocol = protocol.HTTPProtocol
	default:
		return nil, fmt.Errorf("invalid value for 'app-protocol': %v", c.AppProtocol)
	}

	filtered := make([]string, 0, len(c.DisableInitEndpoints))

	for _, e := range c.DisableInitEndpoints {
		e = strings.ToLower(strings.TrimSpace(e))
		if e == "" {
			continue
		}

		if ok := utils.Contains(AllowedDisableInitEndpoints, e); !ok {
			return nil, fmt.Errorf("invalid value for 'disable-init-endpoints': %v", e)
		}

		filtered = append(filtered, e)
	}

	intc.disableInitEndpoints = filtered

	intc.apiListenAddresses = strings.Split(c.DaprAPIListenAddresses, ",")
	if len(intc.apiListenAddresses) == 0 {
		intc.apiListenAddresses = []string{DefaultAPIListenAddress}
	}

	healthProbeInterval := time.Duration(c.AppHealthProbeInterval) * time.Second
	if c.AppHealthProbeInterval <= 0 {
		healthProbeInterval = config.AppHealthConfigDefaultProbeInterval
	}

	healthProbeTimeout := time.Duration(c.AppHealthProbeTimeout) * time.Millisecond
	if c.AppHealthProbeTimeout <= 0 {
		healthProbeTimeout = config.AppHealthConfigDefaultProbeTimeout
	}

	if healthProbeTimeout > healthProbeInterval {
		return nil, errors.New("value for 'health-probe-timeout' must be smaller than 'health-probe-interval'")
	}

	// Also check to ensure no overflow with int32
	// TODO: fix types
	//nolint:gosec
	healthThreshold := int32(c.AppHealthThreshold)
	//nolint:gosec
	if c.AppHealthThreshold < 1 || int32(c.AppHealthThreshold+1) < 0 {
		healthThreshold = config.AppHealthConfigDefaultThreshold
	}

	if c.EnableAppHealthCheck {
		intc.appConnectionConfig.HealthCheck = &config.AppHealthConfig{
			ProbeInterval: healthProbeInterval,
			ProbeTimeout:  healthProbeTimeout,
			ProbeOnly:     true,
			Threshold:     healthThreshold,
		}
	}

	return intc, nil
}

// resolveInternalGRPCPort returns the configured internal gRPC port. An empty
// or "0" port gets a "stable random" port, the same each time the same app
// starts if it is free, otherwise a random one.
func resolveInternalGRPCPort(port, appID string) (int, error) {
	if port == "" || port == "0" {
		p, err := ports.GetStablePort(internalGRPCStablePortStart, appID)
		if err != nil {
			return 0, fmt.Errorf("failed to get free port for internal grpc server: %w", err)
		}
		return p, nil
	}

	p, err := strconv.Atoi(port)
	if err != nil {
		return 0, fmt.Errorf("error parsing dapr-internal-grpc-port: %w", err)
	}
	return p, nil
}
