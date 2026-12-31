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

package options

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/dapr/dapr/pkg/buildinfo"
	"github.com/dapr/dapr/pkg/config"
	"github.com/dapr/dapr/pkg/config/protocol"
	"github.com/dapr/dapr/pkg/cors"
	injectorconsts "github.com/dapr/dapr/pkg/injector/consts"
	"github.com/dapr/dapr/pkg/metrics"
	"github.com/dapr/dapr/pkg/modes"
	"github.com/dapr/dapr/pkg/runtime"
	"github.com/dapr/dapr/pkg/security/consts"
	"github.com/dapr/kit/crypto/spiffe"
	"github.com/dapr/kit/logger"
)

type Options struct {
	AppID                         string
	ComponentsPath                string
	ControlPlaneAddress           string
	ControlPlaneTrustDomain       string
	ControlPlaneNamespace         string
	SentryAddress                 string
	TrustAnchors                  []byte
	AllowedOrigins                string
	EnableProfiling               bool
	AppMaxConcurrency             int
	EnableMTLS                    bool
	AppSSL                        bool
	MaxRequestSize                int // In bytes
	ResourcesPath                 []string
	AppProtocol                   string
	EnableAPILogging              *bool
	RuntimeVersion                bool
	BuildInfo                     bool
	WaitCommand                   bool
	DaprHTTPPort                  string
	DaprAPIGRPCPort               string
	ProfilePort                   string
	DaprInternalGRPCPort          string
	DaprInternalGRPCListenAddress string
	DaprPublicPort                string
	DaprPublicListenAddress       string
	AppPort                       string
	DaprGracefulShutdownSeconds   int
	DaprBlockShutdownDuration     *time.Duration
	ActorsService                 string
	ActorsDisseminationTimeout    time.Duration
	ActorsPlacementStartupTimeout time.Duration
	HotReloadReconcileInterval    time.Duration
	RemindersService              string
	SchedulerAddress              []string
	SchedulerJobStreams           uint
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
	SentryRequestJwtAudiences     []string
	WorkloadKeyAlgorithm          *spiffe.KeyAlgorithm
	Logger                        logger.Options
	Metrics                       *metrics.FlagOptions
	DisableInitEndpoints          []string
	AppBindingOptionsTimeout      time.Duration
}

func New(origArgs []string) (*Options, error) {
	opts := Options{
		EnableAPILogging:          new(bool),
		DaprBlockShutdownDuration: new(time.Duration),
		MaxRequestSize:            runtime.DefaultMaxRequestBodySize,
		ReadBufferSize:            runtime.DefaultReadBufferSize,
	}
	var (
		maxRequestSizeMB     int
		maxBodySize          string
		readBufferSizeKB     int
		readBufferSize       string
		workloadKeyAlgorithm string
	)

	// We are using pflag to parse the CLI flags
	// pflag is a drop-in replacement for the standard library's "flag" package, however…
	// There's one key difference: with the stdlib's "flag" package, there are no short-hand options so options can be defined with a single slash (such as "daprd -mode").
	// With pflag, single slashes are reserved for shorthands.
	// So, we are doing this thing where we iterate through all args and double-up the slash if it's single
	// This works *as long as* we don't start using shorthand flags (which haven't been in use so far).
	args := make([]string, len(origArgs))
	for i, a := range origArgs {
		if len(a) > 2 && a[0] == '-' && a[1] != '-' {
			args[i] = "-" + a
		} else {
			args[i] = a
		}
	}

	// Create a flag set
	fs := pflag.NewFlagSet("daprd", pflag.ExitOnError)
	fs.SortFlags = true

	fs.StringVar(&opts.Mode, "mode", string(modes.StandaloneMode), "Runtime mode for Dapr")
	fs.StringVar(&opts.DaprHTTPPort, "dapr-http-port", strconv.Itoa(runtime.DefaultDaprHTTPPort), "HTTP port for Dapr API to listen on")
	fs.StringVar(&opts.DaprAPIListenAddresses, "dapr-listen-addresses", runtime.DefaultAPIListenAddress, "One or more addresses for the Dapr API to listen on, CSV limited")
	fs.StringVar(&opts.DaprPublicPort, "dapr-public-port", "", "Public port for Dapr Health and Metadata to listen on")
	fs.StringVar(&opts.DaprPublicListenAddress, "dapr-public-listen-address", "", "Public listen address for Dapr Health and Metadata")
	fs.StringVar(&opts.DaprAPIGRPCPort, "dapr-grpc-port", strconv.Itoa(runtime.DefaultDaprAPIGRPCPort), "gRPC port for the Dapr API to listen on")
	fs.StringVar(&opts.DaprInternalGRPCPort, "dapr-internal-grpc-port", "", "gRPC port for the Dapr Internal API to listen on")
	fs.StringVar(&opts.DaprInternalGRPCListenAddress, "dapr-internal-grpc-listen-address", "", "gRPC listen address for the Dapr Internal API")
	fs.StringVar(&opts.AppPort, "app-port", "", "The port the application is listening on")
	fs.StringVar(&opts.ProfilePort, "profile-port", strconv.Itoa(runtime.DefaultProfilePort), "The port for the profile server")
	fs.StringVar(&opts.AppProtocol, "app-protocol", string(protocol.HTTPProtocol), "Protocol for the application: grpc, grpcs, http, https, h2c")
	fs.StringVar(&opts.ComponentsPath, "components-path", "", "Alias for --resources-path")
	fs.MarkDeprecated("components-path", "use --resources-path")
	fs.StringSliceVar(&opts.ResourcesPath, "resources-path", nil, "Path for resources directory. If not specified, no resources will be loaded. Can be passed multiple times")
	fs.StringSliceVar(&opts.Config, "config", nil, "Path to config file, or name of a configuration object. In standalone mode, can be passed multiple times")
	fs.StringVar(&opts.AppID, "app-id", "", "A unique ID for Dapr. Used for Service Discovery and state")
	fs.StringVar(&opts.ControlPlaneAddress, "control-plane-address", "", "Address for a Dapr control plane")
	fs.StringVar(&opts.SentryAddress, "sentry-address", "", "Address for the Sentry CA service")
	fs.StringVar(&opts.ControlPlaneTrustDomain, "control-plane-trust-domain", "localhost", "Trust domain of the Dapr control plane")
	fs.StringVar(&opts.ControlPlaneNamespace, "control-plane-namespace", "default", "Namespace of the Dapr control plane")
	fs.StringSliceVar(&opts.SentryRequestJwtAudiences, "sentry-request-jwt-audiences", nil, "JWT audience list for certificate signing requests. If not specified, the trust domain will be used")
	fs.MarkDeprecated("sentry-request-jwt-audiences", "components now mint JWT SVIDs for any audience on demand")
	fs.StringVar(&workloadKeyAlgorithm, "workload-key-algorithm", spiffe.DefaultKeyAlgorithm.String(), "Algorithm of the private key of the workload's X.509 SVID: 'ed25519', 'ecdsa-p256' (alias 'ecdsa'), 'ecdsa-p384', 'mldsa65' or 'mldsa87'. The ML-DSA (post-quantum) values need Go 1.27 or later builds of every Dapr sidecar and control plane service this sidecar talks to. Components that authenticate with AWS IAM Roles Anywhere need an ECDSA algorithm")
	fs.StringVar(&opts.AllowedOrigins, "allowed-origins", cors.DefaultAllowedOrigins, "Allowed HTTP origins")
	fs.BoolVar(&opts.EnableProfiling, "enable-profiling", false, "Enable profiling")
	fs.BoolVar(&opts.RuntimeVersion, "version", false, "Prints the runtime version")
	fs.BoolVar(&opts.BuildInfo, "build-info", false, "Prints the build info")
	fs.BoolVar(&opts.WaitCommand, "wait", false, "wait for Dapr outbound ready")
	fs.IntVar(&opts.AppMaxConcurrency, "app-max-concurrency", -1, "Controls the concurrency level when forwarding requests to user code; set to -1 for no limits")
	fs.BoolVar(&opts.EnableMTLS, "enable-mtls", false, "Enables automatic mTLS for daprd-to-daprd communication channels")
	fs.BoolVar(&opts.AppSSL, "app-ssl", false, "Sets the URI scheme of the app to https and attempts a TLS connection")
	fs.MarkDeprecated("app-ssl", "use '--app-protocol https|grpcs'")
	fs.IntVar(&maxRequestSizeMB, "dapr-http-max-request-size", runtime.DefaultMaxRequestBodySize>>20, "Max size of request body in MB")
	fs.MarkDeprecated("dapr-http-max-request-size", "use '--max-body-size' with the same number and an 'Mi' suffix, for example '--max-body-size 4Mi'")
	fs.StringVar(&maxBodySize, "max-body-size", strconv.Itoa(runtime.DefaultMaxRequestBodySize>>20)+"Mi", "Max size of request body for the Dapr HTTP and gRPC servers, as a resource quantity")
	fs.IntVar(&readBufferSizeKB, "dapr-http-read-buffer-size", runtime.DefaultReadBufferSize>>10, "Max size of read buffer, in KB (also used to handle request headers)")
	fs.MarkDeprecated("dapr-http-read-buffer-size", "use '--read-buffer-size "+strconv.Itoa(runtime.DefaultReadBufferSize>>10)+"Ki'")
	fs.StringVar(&readBufferSize, "read-buffer-size", strconv.Itoa(runtime.DefaultReadBufferSize>>10)+"Ki", "Max size of read buffer, as a resource quantity (also used to handle request headers)")
	fs.StringVar(&opts.UnixDomainSocket, "unix-domain-socket", "", "Path to a unix domain socket dir mount. If specified, Dapr API servers will use Unix Domain Sockets")
	fs.IntVar(&opts.DaprGracefulShutdownSeconds, "dapr-graceful-shutdown-seconds", int(runtime.DefaultGracefulShutdownDuration/time.Second), "Graceful shutdown time in seconds")
	fs.DurationVar(opts.DaprBlockShutdownDuration, "dapr-block-shutdown-duration", 0, "If enabled, will block graceful shutdown after terminate signal is received until either the given duration has elapsed or the app reports unhealthy. Disabled by default")
	fs.BoolVar(opts.EnableAPILogging, "enable-api-logging", false, "Enable API logging for API calls")
	fs.BoolVar(&opts.DisableBuiltinK8sSecretStore, "disable-builtin-k8s-secret-store", false, "Disable the built-in Kubernetes Secret Store")
	fs.BoolVar(&opts.EnableAppHealthCheck, "enable-app-health-check", false, "Enable health checks for the application using the protocol defined with app-protocol")
	fs.StringVar(&opts.AppHealthCheckPath, "app-health-check-path", runtime.DefaultAppHealthCheckPath, "Path used for health checks; HTTP only")
	fs.IntVar(&opts.AppHealthProbeInterval, "app-health-probe-interval", int(config.AppHealthConfigDefaultProbeInterval/time.Second), "Interval to probe for the health of the app in seconds")
	fs.IntVar(&opts.AppHealthProbeTimeout, "app-health-probe-timeout", int(config.AppHealthConfigDefaultProbeTimeout/time.Millisecond), "Timeout for app health probes in milliseconds")
	fs.IntVar(&opts.AppHealthThreshold, "app-health-threshold", int(config.AppHealthConfigDefaultThreshold), "Number of consecutive failures for the app to be considered unhealthy")
	fs.StringVar(&opts.AppChannelAddress, "app-channel-address", runtime.DefaultChannelAddress, "The network address the application listens on")
	fs.StringSliceVar(&opts.DisableInitEndpoints, "disable-init-endpoints", nil, "List of initialization endpoints to disable. Supported values: config, subscribe,. If not specified, all endpoints will be enabled")

	// Add flags for actors, placement, and reminders
	// --placement-host-address is a legacy (but not deprecated) flag that is translated to the actors-service flag
	var placementServiceHostAddr string
	fs.StringVar(&placementServiceHostAddr, "placement-host-address", "", "Addresses for Dapr Actor Placement servers (overrides actors-service)")
	fs.StringSliceVar(&opts.SchedulerAddress, "scheduler-host-address", nil, "Addresses of the Scheduler service instance(s), as comma separated host:port pairs")
	fs.UintVar(&opts.SchedulerJobStreams, "scheduler-job-streams", 3, "The number of active job streams to connect to the Scheduler service")
	fs.DurationVar(&opts.ActorsDisseminationTimeout, "actors-disseminate-timeout", runtime.DefaultActorsDisseminationTimeout, "Timeout for the daprd-side actor placement dissemination round; if exceeded, daprd resets its placement stream and halts hosted actors. Should be greater than the placement service --disseminate-timeout (default 8s).")
	fs.DurationVar(&opts.ActorsPlacementStartupTimeout, "actors-placement-startup-timeout", runtime.DefaultActorsPlacementStartupTimeout, "Timeout for a scheduler placement advertisement at startup before falling back to the configured placement service. Should exceed the app health probe budget, as the scheduler only advertises once this sidecar's jobs stream registers. Only meaningful while a placement service is configured, and retires with the placement service.")
	fs.DurationVar(&opts.HotReloadReconcileInterval, "hot-reload-reconcile-interval", 0, "Period of the hot-reload backup reconcile that lists resources and reconciles any the event watch missed, e.g. '30s'. Zero uses the default (60s)")
	fs.DurationVar(&opts.AppBindingOptionsTimeout, "app-binding-options-timeout", config.DefaultAppBindingOptionsTimeout, "Timeout for input binding subscription discovery requests to the app (HTTP OPTIONS or gRPC ListInputBindings). Increase for apps with slow startup (e.g. JVM/JIT workloads). Non-positive values use the default.")

	// DEPRECATED.
	fs.StringVar(&opts.RemindersService, "reminders-service", "", "Type and address of the reminders service, in the format 'type:address'")
	fs.StringVar(&opts.ActorsService, "actors-service", "", "Type and address of the actors service, in the format 'type:address'")
	fs.MarkHidden("reminders-service")
	fs.MarkHidden("actors-service")
	fs.MarkDeprecated("reminders-service", "flag no longer has any effect")
	fs.MarkDeprecated("actors-service", "flag no longer has any effect")

	// Add flags for logger and metrics
	opts.Logger = logger.DefaultOptions()
	opts.Logger.AttachCmdFlags(fs.StringVar, fs.BoolVar)

	opts.Metrics = metrics.DefaultFlagOptions()
	opts.Metrics.AttachCmdFlags(fs.StringVar, fs.BoolVar)

	// Ignore errors; flagset is set for ExitOnError
	_ = fs.Parse(args)

	// flag.Parse() will always set a value to "enableAPILogging", and it will be false whether it's explicitly set to false or unset
	// For this flag, we need the third state (unset) so we need to do a bit more work here to check if it's unset, then mark "enableAPILogging" as nil
	if !*opts.EnableAPILogging && !fs.Changed("enable-api-logging") {
		opts.EnableAPILogging = nil
	}

	// If placement-host-address is set, that always takes priority over actors-service
	if placementServiceHostAddr != "" {
		opts.ActorsService = "placement:" + placementServiceHostAddr
	}

	// Max body size
	// max-body-size has priority over dapr-http-max-request-size
	if fs.Changed("max-body-size") {
		q, err := resource.ParseQuantity(maxBodySize)
		if err != nil {
			return nil, fmt.Errorf("invalid value for 'max-body-size' option: %w", err)
		}
		opts.MaxRequestSize, err = getQuantityBytes(q)
		if err != nil {
			return nil, fmt.Errorf("invalid value for 'max-body-size' option: %w", err)
		}
	} else if fs.Changed("dapr-http-max-request-size") {
		if maxRequestSizeMB > 0 {
			opts.MaxRequestSize = maxRequestSizeMB << 20
		} else {
			opts.MaxRequestSize = maxRequestSizeMB
		}
	}

	// Read buffer size
	// read-buffer-size has priority over dapr-http-read-buffer-size
	if fs.Changed("read-buffer-size") {
		q, err := resource.ParseQuantity(readBufferSize)
		if err != nil {
			return nil, fmt.Errorf("invalid value for 'read-buffer-size' option: %w", err)
		}
		opts.ReadBufferSize, err = getQuantityBytes(q)
		if err != nil {
			return nil, fmt.Errorf("invalid value for 'read-buffer-size' option: %w", err)
		}
	} else if fs.Changed("dapr-http-read-buffer-size") {
		if readBufferSizeKB > 0 {
			opts.ReadBufferSize = readBufferSizeKB << 10
		} else {
			opts.ReadBufferSize = readBufferSizeKB
		}
	}

	opts.TrustAnchors = []byte(os.Getenv(consts.TrustAnchorsEnvVar))

	if !fs.Changed("control-plane-namespace") {
		ns, ok := os.LookupEnv(consts.ControlPlaneNamespaceEnvVar)
		if ok {
			opts.ControlPlaneNamespace = ns
		}
	}

	if !fs.Changed("control-plane-trust-domain") {
		td, ok := os.LookupEnv(consts.ControlPlaneTrustDomainEnvVar)
		if ok {
			opts.ControlPlaneTrustDomain = td
		}
	}

	if !fs.Changed("dapr-block-shutdown-duration") {
		opts.DaprBlockShutdownDuration = nil
	}

	// TODO: @joshvanl: remove in 1.18
	if !fs.Changed("scheduler-host-address") {
		addr, ok := os.LookupEnv(injectorconsts.SchedulerHostAddressDNSAEnvVar)
		if ok {
			opts.SchedulerAddress = strings.Split(addr, ",")
		}
	}

	if !fs.Changed("workload-key-algorithm") {
		// A variable that is set but empty counts as unset.
		if alg := os.Getenv(consts.WorkloadKeyAlgorithmEnvVar); alg != "" {
			workloadKeyAlgorithm = alg
		}
	}

	keyAlg, err := spiffe.ParseKeyAlgorithm(workloadKeyAlgorithm)
	if err != nil {
		return nil, fmt.Errorf("invalid value for 'workload-key-algorithm' option: %w", err)
	}
	switch keyAlg {
	case spiffe.KeyAlgorithmRSA, spiffe.KeyAlgorithmRSA3072, spiffe.KeyAlgorithmRSA4096:
		// RSA has never been accepted for sidecars.
		return nil, fmt.Errorf("invalid value for 'workload-key-algorithm' option: RSA is not supported for workloads, got %q", workloadKeyAlgorithm)
	default:
		opts.WorkloadKeyAlgorithm = &keyAlg
	}

	if opts.ActorsDisseminationTimeout <= 0 {
		return nil, fmt.Errorf("invalid value for 'actors-disseminate-timeout' option: must be positive, got %s", opts.ActorsDisseminationTimeout)
	}

	if opts.ActorsPlacementStartupTimeout <= 0 {
		return nil, fmt.Errorf("invalid value for 'actors-placement-startup-timeout' option: must be positive, got %s", opts.ActorsPlacementStartupTimeout)
	}

	if opts.HotReloadReconcileInterval < 0 {
		return nil, fmt.Errorf("invalid value for 'hot-reload-reconcile-interval' option: must not be negative, got %s", opts.HotReloadReconcileInterval)
	}

	if opts.DaprBlockShutdownDuration != nil && *opts.DaprBlockShutdownDuration < 0 {
		return nil, fmt.Errorf("invalid value for 'dapr-block-shutdown-duration' option: must not be negative, got %s", *opts.DaprBlockShutdownDuration)
	}

	return &opts, nil
}

// getQuantityBytes returns the number of bytes in the quantity.
func getQuantityBytes(q resource.Quantity) (int, error) {
	if q.IsZero() {
		return 0, nil
	}

	val, ok := q.AsInt64()
	if !ok || (buildinfo.PtrSize == 32 && val > math.MaxInt32) {
		return 0, fmt.Errorf("cannot get bytes from resource quantity value '%v'", q)
	}

	return int(val), nil
}
