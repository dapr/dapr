package handlers

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	stdstrings "strings"

	"github.com/argoproj/argo-rollouts/pkg/apis/rollouts"
	argov1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/dapr/dapr/pkg/injector/annotations"
	"github.com/dapr/dapr/pkg/operator/meta"
	"github.com/dapr/dapr/pkg/operator/monitoring"
	"github.com/dapr/dapr/pkg/validation"
	"github.com/dapr/kit/logger"
	"github.com/dapr/kit/ptr"
	"github.com/dapr/kit/strings"
)

const (
	daprSidecarHTTPPortName            = "dapr-http"
	daprSidecarAPIGRPCPortName         = "dapr-grpc"
	daprSidecarInternalGRPCPortName    = "dapr-internal"
	daprSidecarMetricsPortName         = "dapr-metrics"
	daprSidecarHTTPPort                = 3500
	daprSidecarDefaultAPIGRPCPort      = 50001
	daprSidecarDefaultInternalGRPCPort = 50002
	appProtocolHTTP                    = "http"
	appProtocolGRPC                    = "grpc"
	appProtocolTLS                     = "tls"
	defaultMetricsEnabled              = true
	defaultMetricsPort                 = 9090
	clusterIPNone                      = "None"
	daprServiceOwnerField              = ".metadata.controller"
	annotationPrometheusProbe          = "prometheus.io/probe"
	annotationPrometheusScrape         = "prometheus.io/scrape"
	annotationPrometheusPort           = "prometheus.io/port"
	annotationPrometheusPath           = "prometheus.io/path"
)

var log = logger.NewLogger("dapr.operator.handlers")

var defaultOptions = &Options{
	ArgoRolloutServiceReconcilerEnabled: false,
}

type Options struct {
	ArgoRolloutServiceReconcilerEnabled bool
	MTLSEnabled                         bool
}

// DaprHandler handles the lifetime for Dapr CRDs.
type DaprHandler struct {
	mgr ctrl.Manager

	client.Client
	Scheme                              *runtime.Scheme
	argoRolloutServiceReconcilerEnabled bool
	mtlsEnabled                         bool
}

type Reconciler struct {
	*DaprHandler
	newWrapper func() ObjectWrapper
}

// NewDaprHandler returns a new Dapr handler.
// This is a reconciler that watches all Deployment and StatefulSet resources and ensures that a matching Service resource is deployed to allow Dapr sidecar-to-sidecar communication and access to other ports.
func NewDaprHandler(mgr ctrl.Manager) *DaprHandler {
	return NewDaprHandlerWithOptions(mgr, defaultOptions)
}

// NewDaprHandlerWithOptions returns a new Dapr handler with options.
func NewDaprHandlerWithOptions(mgr ctrl.Manager, opts *Options) *DaprHandler {
	return &DaprHandler{
		mgr: mgr,

		Client:                              mgr.GetClient(),
		Scheme:                              mgr.GetScheme(),
		argoRolloutServiceReconcilerEnabled: opts.ArgoRolloutServiceReconcilerEnabled,
		mtlsEnabled:                         opts.MTLSEnabled,
	}
}

// Init allows for various startup tasks.
func (h *DaprHandler) Init(ctx context.Context) error {
	err := h.mgr.GetFieldIndexer().IndexField(
		ctx,
		&corev1.Service{},
		daprServiceOwnerField,
		func(rawObj client.Object) []string {
			svc := rawObj.(*corev1.Service)
			owner := metaV1.GetControllerOf(svc)
			if h.isReconciled(owner) {
				return []string{owner.Name}
			}
			return nil
		},
	)
	if err != nil {
		return err
	}

	err = ctrl.NewControllerManagedBy(h.mgr).
		For(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 100,
		}).
		Complete(&Reconciler{
			DaprHandler: h,
			newWrapper: func() ObjectWrapper {
				return &DeploymentWrapper{}
			},
		})
	if err != nil {
		return err
	}

	err = ctrl.NewControllerManagedBy(h.mgr).
		For(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 100,
		}).
		Complete(&Reconciler{
			DaprHandler: h,
			newWrapper: func() ObjectWrapper {
				return &StatefulSetWrapper{}
			},
		})
	if err != nil {
		return err
	}

	if h.argoRolloutServiceReconcilerEnabled {
		err = ctrl.NewControllerManagedBy(h.mgr).
			For(&argov1alpha1.Rollout{}).
			Owns(&corev1.Service{}).
			WithOptions(controller.Options{
				MaxConcurrentReconciles: 100,
			}).
			Complete(&Reconciler{
				DaprHandler: h,
				newWrapper: func() ObjectWrapper {
					return &RolloutWrapper{}
				},
			})
		if err != nil {
			return err
		}
	}

	return nil
}

func (h *DaprHandler) daprServiceName(appID string) string {
	return appID + "-dapr"
}

// Reconcile the expected services for Deployment and StatefulSet resources annotated for Dapr.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// var wrapper appsv1.Deployment | appsv1.StatefulSet
	wrapper := r.newWrapper()

	expectedService := false
	err := r.Get(ctx, req.NamespacedName, wrapper.GetObject())
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Kubernetes garbage collection handles owned Services after workload deletion.
			return ctrl.Result{}, nil
		} else {
			log.Errorf("unable to get deployment, %s, err: %s", req.NamespacedName, err)
			return ctrl.Result{}, err
		}
	} else {
		if wrapper.GetObject().GetDeletionTimestamp() != nil {
			// Do not override an orphan deletion request; leave dependent deletion to Kubernetes.
			return ctrl.Result{}, nil
		} else {
			expectedService = r.isAnnotatedForDapr(wrapper)
			if !expectedService {
				if err = r.cleanupDaprServices(ctx, req.Namespace, wrapper.GetObject(), ""); err != nil {
					log.Errorf("failed to ensure dapr service absent, err: %v", err)
					return ctrl.Result{Requeue: true}, err
				}
			}
		}
	}

	if expectedService {
		err := r.ensureDaprServicePresent(ctx, req.Namespace, wrapper)
		if err != nil {
			log.Errorf("failed to ensure dapr service present, err: %v", err)
			return ctrl.Result{Requeue: true}, err
		}
		if err := r.cleanupDaprServices(ctx, req.Namespace, wrapper.GetObject(), r.daprServiceName(r.getAppID(wrapper))); err != nil {
			log.Errorf("failed to remove old dapr services, err: %v", err)
			return ctrl.Result{Requeue: true}, err
		}
	}

	return ctrl.Result{}, nil
}

func (r *Reconciler) ownerKind(wrapper ObjectWrapper) string {
	return r.ownerKindForObject(wrapper.GetObject())
}

func (r *Reconciler) ownerKindForObject(workload client.Object) string {
	switch workload.(type) {
	case *appsv1.Deployment:
		return "Deployment"
	case *appsv1.StatefulSet:
		return "StatefulSet"
	case *argov1alpha1.Rollout:
		return rollouts.RolloutKind
	default:
		return ""
	}
}

// cleanupDaprServices removes companion Services owned by the workload, except the current one when enabled.
func (h *DaprHandler) cleanupDaprServices(ctx context.Context, namespace string, workload client.Object, keepServiceName string) error {
	var services corev1.ServiceList
	if err := h.List(ctx, &services, client.InNamespace(namespace)); err != nil {
		return err
	}

	var deleteErrors []error
	for i := range services.Items {
		service := &services.Items[i]
		if service.Name == keepServiceName {
			continue
		}
		owner := metaV1.GetControllerOf(service)
		if owner == nil ||
			!h.isReconciled(owner) ||
			owner.Name != workload.GetName() ||
			owner.UID != workload.GetUID() ||
			owner.Kind != (&Reconciler{}).ownerKindForObject(workload) ||
			!h.isDaprCompanionService(service) {
			continue
		}

		if service.DeletionTimestamp != nil {
			log.Infof("Dapr companion service %s/%s is already being deleted", namespace, service.Name)
			continue
		}

		uid, resourceVersion := service.UID, service.ResourceVersion
		if err := h.Delete(ctx, service, client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			deleteErrors = append(deleteErrors, fmt.Errorf("unable to delete Dapr service %s/%s: %w", namespace, service.Name, err))
			continue
		}

		deletedAppID := service.Annotations[annotations.KeyAppID]
		if deletedAppID != "" {
			monitoring.RecordServiceDeletedCount(deletedAppID)
		}
		log.Debugf("deleted service: %s/%s", namespace, service.Name)
	}

	return errors.Join(deleteErrors...)
}

func (h *DaprHandler) isDaprCompanionService(service *corev1.Service) bool {
	return service.Labels[annotations.KeyEnabled] == "true" &&
		service.Annotations[annotations.KeyAppID] != ""
}

func (h *DaprHandler) ensureDaprServicePresent(ctx context.Context, namespace string, wrapper ObjectWrapper) error {
	appID := h.getAppID(wrapper)
	err := validation.ValidateKubernetesAppID(appID)
	if err != nil {
		return err
	}

	daprSvcName := types.NamespacedName{
		Namespace: namespace,
		Name:      h.daprServiceName(appID),
	}
	var daprSvc corev1.Service
	err = h.Get(ctx, daprSvcName, &daprSvc)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Debugf("no service for wrapper found, wrapper: %s/%s", namespace, daprSvcName.Name)
			return h.createDaprService(ctx, daprSvcName, wrapper)
		}
		log.Errorf("unable to get service, %s, err: %s", daprSvcName, err)
		return err
	}
	owner := metaV1.GetControllerOf(&daprSvc)
	if owner == nil || !h.isReconciled(owner) || owner.Name != wrapper.GetObject().GetName() || owner.UID != wrapper.GetObject().GetUID() || owner.Kind != (&Reconciler{}).ownerKind(wrapper) {
		return fmt.Errorf("Dapr companion service %s is already present but is not owned by workload %s/%s; refusing to replace it", daprSvcName, namespace, wrapper.GetObject().GetName())
	}

	err = h.patchDaprService(ctx, daprSvcName, wrapper, daprSvc)
	if err != nil {
		log.Errorf("unable to update service, %s, err: %s", daprSvcName, err)
		return err
	}

	return nil
}

func (h *DaprHandler) patchDaprService(ctx context.Context, expectedService types.NamespacedName, wrapper ObjectWrapper, daprSvc corev1.Service) error {
	appID := h.getAppID(wrapper)
	service := h.createDaprServiceValues(ctx, expectedService, wrapper, appID)

	err := ctrl.SetControllerReference(wrapper.GetObject(), service, h.Scheme)
	if err != nil {
		return err
	}

	service.ResourceVersion = daprSvc.ResourceVersion

	err = h.Update(ctx, service)
	if err != nil {
		return err
	}

	monitoring.RecordServiceUpdatedCount(appID)
	return nil
}

func (h *DaprHandler) createDaprService(ctx context.Context, expectedService types.NamespacedName, wrapper ObjectWrapper) error {
	appID := h.getAppID(wrapper)
	service := h.createDaprServiceValues(ctx, expectedService, wrapper, appID)

	err := ctrl.SetControllerReference(wrapper.GetObject(), service, h.Scheme)
	if err != nil {
		return err
	}
	err = h.Create(ctx, service)
	if err != nil {
		log.Errorf("unable to create Dapr service for wrapper, service: %s, err: %s", expectedService, err)
		return err
	}
	log.Debugf("created service: %s", expectedService)
	monitoring.RecordServiceCreatedCount(appID)
	return nil
}

func (h *DaprHandler) createDaprServiceValues(ctx context.Context, expectedService types.NamespacedName, wrapper ObjectWrapper, appID string) *corev1.Service {
	enableMetrics := h.getEnableMetrics(wrapper)
	metricsPort := h.getMetricsPort(wrapper)
	log.Debugf("enableMetrics: %v", enableMetrics)

	annotationsMap := map[string]string{
		annotations.KeyAppID: appID,
	}

	if enableMetrics {
		annotationsMap[annotationPrometheusProbe] = "true"
		annotationsMap[annotationPrometheusScrape] = "true" // WARN: deprecated as of v1.7 please use prometheus.io/probe instead.
		annotationsMap[annotationPrometheusPort] = strconv.FormatInt(int64(metricsPort), 10)
		annotationsMap[annotationPrometheusPath] = "/"
	}

	if val, ok := wrapper.GetTemplateAnnotations()[annotations.KeySidecarSvcAnnotations]; ok {
		pairs := stdstrings.SplitSeq(val, ",")
		for pair := range pairs {
			pair = stdstrings.TrimSpace(pair)
			key, value, found := stdstrings.Cut(pair, "=")
			if found && key != "" {
				key = stdstrings.TrimSpace(key)

				if _, ok := annotationsMap[key]; ok {
					log.Warnf("Ignoring reserved annotation %q as it operator-managed", key)
					continue
				}
				annotationsMap[key] = stdstrings.TrimSpace(value)
			}
		}
	}

	grpcPort := h.getGRPCPort(wrapper)
	internalGRPCPort := h.getInternalGRPCPort(wrapper)

	// The internal port serves gRPC wrapped in Dapr mTLS when mTLS is enabled.
	// Declare tls rather than grpc in that case so service meshes do not parse
	// the traffic as plaintext h2c.
	internalAppProtocol := appProtocolGRPC
	if h.mtlsEnabled {
		internalAppProtocol = appProtocolTLS
	}

	return &corev1.Service{
		ObjectMeta: metaV1.ObjectMeta{
			Name:        expectedService.Name,
			Namespace:   expectedService.Namespace,
			Labels:      map[string]string{annotations.KeyEnabled: "true"},
			Annotations: annotationsMap,
		},
		Spec: corev1.ServiceSpec{
			Selector:  wrapper.GetMatchLabels(),
			ClusterIP: clusterIPNone,
			Ports: []corev1.ServicePort{
				{
					Protocol:    corev1.ProtocolTCP,
					Port:        80,
					TargetPort:  intstr.FromInt(daprSidecarHTTPPort),
					Name:        daprSidecarHTTPPortName,
					AppProtocol: ptr.Of(appProtocolHTTP),
				},
				{
					Protocol:    corev1.ProtocolTCP,
					Port:        grpcPort,
					TargetPort:  intstr.FromInt32(grpcPort),
					Name:        daprSidecarAPIGRPCPortName,
					AppProtocol: ptr.Of(appProtocolGRPC),
				},
				{
					Protocol:    corev1.ProtocolTCP,
					Port:        internalGRPCPort,
					TargetPort:  intstr.FromInt32(internalGRPCPort),
					Name:        daprSidecarInternalGRPCPortName,
					AppProtocol: ptr.Of(internalAppProtocol),
				},
				{
					Protocol:    corev1.ProtocolTCP,
					Port:        metricsPort,
					TargetPort:  intstr.FromInt32(metricsPort),
					Name:        daprSidecarMetricsPortName,
					AppProtocol: ptr.Of(appProtocolHTTP),
				},
			},
		},
	}
}

func (h *DaprHandler) getAppID(wrapper ObjectWrapper) string {
	annotationsMap := wrapper.GetTemplateAnnotations()
	return annotationsMap[annotations.KeyAppID]
}

func (h *DaprHandler) isAnnotatedForDapr(wrapper ObjectWrapper) bool {
	return meta.IsAnnotatedForDapr(wrapper.GetTemplateAnnotations())
}

func (h *DaprHandler) getEnableMetrics(wrapper ObjectWrapper) bool {
	annotationsMap := wrapper.GetTemplateAnnotations()
	enableMetrics := defaultMetricsEnabled
	if val := annotationsMap[annotations.KeyEnableMetrics]; val != "" {
		enableMetrics = strings.IsTruthy(val)
	}
	return enableMetrics
}

func (h *DaprHandler) getMetricsPort(wrapper ObjectWrapper) int32 {
	return meta.GetAnnotationIntValueOrDefault(wrapper.GetTemplateAnnotations(), annotations.KeyMetricsPort, defaultMetricsPort)
}

func (h *DaprHandler) getGRPCPort(wrapper ObjectWrapper) int32 {
	return meta.GetAnnotationIntValueOrDefault(wrapper.GetTemplateAnnotations(), annotations.KeyAPIGRPCPort, daprSidecarDefaultAPIGRPCPort)
}

func (h *DaprHandler) getInternalGRPCPort(wrapper ObjectWrapper) int32 {
	return meta.GetAnnotationIntValueOrDefault(wrapper.GetTemplateAnnotations(), annotations.KeyInternalGRPCPort, daprSidecarDefaultInternalGRPCPort)
}

func (h *DaprHandler) isReconciled(owner *metaV1.OwnerReference) bool {
	if owner == nil {
		return false
	}

	switch owner.APIVersion {
	case appsv1.SchemeGroupVersion.String():
		return owner.Kind == "Deployment" || owner.Kind == "StatefulSet"
	case argov1alpha1.SchemeGroupVersion.String():
		return h.argoRolloutServiceReconcilerEnabled && owner.Kind == rollouts.RolloutKind
	}

	return false
}
