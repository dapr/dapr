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

package service

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	jsonserializer "k8s.io/apimachinery/pkg/runtime/serializer/json"
	"k8s.io/client-go/kubernetes"

	scheme "github.com/dapr/dapr/pkg/client/clientset/versioned"
	"github.com/dapr/dapr/pkg/healthz"
	"github.com/dapr/dapr/pkg/injector/annotations"
	"github.com/dapr/kit/logger"
)

const (
	getKubernetesServiceAccountTimeoutSeconds = 10
	systemGroup                               = "system:masters"
	serviceAccountUserInfoPrefix              = "system:serviceaccount:"
)

var log = logger.NewLogger("dapr.injector.service")

var AllowedServiceAccountInfos = []string{
	"kube-system:replicaset-controller",
	"kube-system:replication-controller",
	"kube-system:deployment-controller",
	"kube-system:cronjob-controller",
	"kube-system:job-controller",
	"kube-system:statefulset-controller",
	"kube-system:daemon-set-controller",
	"openshift-operator-lifecycle-manager:olm-operator-serviceaccount",
	"tekton-pipelines:tekton-pipelines-controller",
	//nolint:misspell
	"mirrord:mirrord-operator",
}

type (
	currentTrustAnchorsFn func(context.Context) (ca []byte, err error)
)

// Injector is the interface for the Dapr runtime sidecar injection component.
type Injector interface {
	Run(context.Context, *tls.Config, spiffeid.ID, currentTrustAnchorsFn) error
}

type Options struct {
	AuthUIDs         []string
	Config           Config
	DaprClient       scheme.Interface
	KubeClient       kubernetes.Interface
	Port             int
	ListenAddress    string
	Healthz          healthz.Healthz
	SchedulerEnabled bool

	ControlPlaneNamespace   string
	ControlPlaneTrustDomain string
}

type injector struct {
	config       Config
	deserializer runtime.Decoder
	server       *http.Server
	kubeClient   kubernetes.Interface
	daprClient   scheme.Interface
	authUIDs     []string

	port                    int
	controlPlaneNamespace   string
	controlPlaneTrustDomain string
	currentTrustAnchors     currentTrustAnchorsFn
	sentrySPIFFEID          spiffeid.ID
	schedulerEnabled        bool

	htarget              healthz.Target
	namespaceNameMatcher func(namespace, name string) bool
	running              atomic.Bool
}

// errorToAdmissionResponse is a helper function to create an AdmissionResponse
// with an embedded error.
func errorToAdmissionResponse(err error) *admissionv1.AdmissionResponse {
	return &admissionv1.AdmissionResponse{
		Result: &metav1.Status{
			Message: err.Error(),
		},
	}
}

// getAppIDFromRequest returns the app ID for the pod, which is used for diagnostics purposes only
func getAppIDFromRequest(req *admissionv1.AdmissionRequest) (appID string) {
	if req == nil {
		return ""
	}

	// Parse the request as a pod
	var pod corev1.Pod
	err := json.Unmarshal(req.Object.Raw, &pod)
	if err != nil {
		log.Warnf("could not unmarshal raw object: %v", err)
		return ""
	}

	// Search for an app-id in the annotations first
	for k, v := range pod.GetObjectMeta().GetAnnotations() {
		if k == annotations.KeyAppID {
			return v
		}
	}

	// Fallback to pod name
	return pod.GetName()
}

// NewInjector returns a new Injector instance with the given config.
func NewInjector(opts Options) (Injector, error) {
	mux := http.NewServeMux()
	emptyScheme := runtime.NewScheme()

	i := &injector{
		config: opts.Config,
		port:   opts.Port,
		// Decode JSON only. The API server always sends admission reviews as
		// JSON and the handler rejects any other Content-Type, but a universal
		// deserializer would still sniff the body and fall back to YAML, whose
		// anchors/aliases expand to an unbounded amount of memory from a small
		// unauthenticated request.
		deserializer: jsonserializer.NewSerializerWithOptions(
			jsonserializer.DefaultMetaFactory, emptyScheme, emptyScheme, jsonserializer.SerializerOptions{},
		),
		server: &http.Server{
			Addr:              fmt.Sprintf("%s:%d", opts.ListenAddress, opts.Port),
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
			// Bound the time to receive the whole request so a stalled body
			// cannot hold its buffer indefinitely. The API server gives up on
			// a webhook after at most 30 seconds (the maximum timeoutSeconds).
			ReadTimeout: 30 * time.Second,
			// Without this the read timeout would also apply to idle keep-alive
			// connections from the API server.
			IdleTimeout: 90 * time.Second,
		},
		kubeClient:              opts.KubeClient,
		daprClient:              opts.DaprClient,
		authUIDs:                opts.AuthUIDs,
		controlPlaneNamespace:   opts.ControlPlaneNamespace,
		controlPlaneTrustDomain: opts.ControlPlaneTrustDomain,
		htarget:                 opts.Healthz.AddTarget("injector-service"),
		schedulerEnabled:        opts.SchedulerEnabled,
	}

	// All service account entries are matched using glob syntax (*, ?, [...]).
	// This is backwards-compatible because exact names and trailing-* prefixes
	// are valid glob patterns with identical semantics.
	patterns := []string{}
	patterns = append(patterns, AllowedServiceAccountInfos...)
	if opts.Config.AllowedServiceAccounts != "" {
		patterns = append(patterns, strings.Split(opts.Config.AllowedServiceAccounts, ",")...)
	}
	if opts.Config.AllowedServiceAccountsPrefixNames != "" {
		log.Warn("ALLOWED_SERVICE_ACCOUNTS_PREFIX_NAMES is deprecated; use ALLOWED_SERVICE_ACCOUNTS instead, which now supports glob patterns")
		patterns = append(patterns, strings.Split(opts.Config.AllowedServiceAccountsPrefixNames, ",")...)
	}
	matcher, err := NewServiceAccountMatcher(patterns...)
	if err != nil {
		return nil, err
	}
	i.namespaceNameMatcher = matcher

	mux.HandleFunc("/mutate", i.handleRequest)
	return i, nil
}

// AllowedControllersServiceAccountUID returns an array of UID, list of allowed
// service account on the webhook handler.
// NOTE: These UIDs overlap with the name-based matcher built in NewInjector via
// NewServiceAccountMatcher only for exact "namespace:name" entries (including
// those in AllowedServiceAccountInfos). Glob/pattern-based matches are handled
// solely by the matcher; this UID-based path is kept as defense-in-depth for
// isAuthorizedUser.
func AllowedControllersServiceAccountUID(ctx context.Context, cfg Config, kubeClient kubernetes.Interface) ([]string, error) {
	allowedList := []string{}
	if cfg.AllowedServiceAccounts != "" {
		allowedList = append(allowedList, strings.Split(cfg.AllowedServiceAccounts, ",")...)
	}
	allowedList = append(allowedList, AllowedServiceAccountInfos...)

	return getServiceAccount(ctx, kubeClient, allowedList)
}

// getServiceAccount parses "service-account:namespace" k/v list and returns an array of UID.
func getServiceAccount(ctx context.Context, kubeClient kubernetes.Interface, allowedServiceAccountInfos []string) ([]string, error) {
	ctxWithTimeout, cancel := context.WithTimeout(ctx, getKubernetesServiceAccountTimeoutSeconds*time.Second)
	defer cancel()

	serviceaccounts, err := kubeClient.CoreV1().ServiceAccounts("").List(ctxWithTimeout, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	allowedUids := []string{}

	for _, allowedServiceInfo := range allowedServiceAccountInfos {
		serviceAccountInfo := strings.Split(allowedServiceInfo, ":")
		if len(serviceAccountInfo) != 2 {
			log.Warnf("Ignoring malformed allowed service account %q, expected \"namespace:name\"", allowedServiceInfo)
			continue
		}
		found := false
		for _, sa := range serviceaccounts.Items {
			if sa.Namespace == serviceAccountInfo[0] && sa.Name == serviceAccountInfo[1] {
				allowedUids = append(allowedUids, string(sa.UID))
				found = true
				break
			}
		}
		if !found {
			log.Warnf("Unable to get SA %s UID", allowedServiceInfo)
		}
	}

	return allowedUids, nil
}

func (i *injector) Run(ctx context.Context, tlsConfig *tls.Config, sentryID spiffeid.ID, currentTrustAnchors currentTrustAnchorsFn) error {
	if !i.running.CompareAndSwap(false, true) {
		return errors.New("injector already running")
	}

	i.currentTrustAnchors = currentTrustAnchors
	i.sentrySPIFFEID = sentryID

	ln, err := tls.Listen("tcp", fmt.Sprintf(":%d", i.port), tlsConfig)
	if err != nil {
		return fmt.Errorf("error while starting injector: %w", err)
	}

	log.Infof("Sidecar injector is listening on %s, patching Dapr-enabled pods", ln.Addr())

	errCh := make(chan error, 1)
	go func() {
		err := i.server.Serve(ln)
		if !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("sidecar injector error: %w", err)
			return
		}
		errCh <- nil
	}()

	i.htarget.Ready()

	select {
	case <-ctx.Done():
		log.Info("Sidecar injector is shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := i.server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("error while shutting down injector: %v; %v", err, <-errCh)
		}
		return <-errCh
	case err := <-errCh:
		return err
	}
}
