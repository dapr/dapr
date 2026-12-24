package handlers

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	argov1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dapr/dapr/pkg/injector/annotations"
	"github.com/dapr/dapr/pkg/operator/testobjects"
	dapr_testing "github.com/dapr/dapr/pkg/testing"
)

func TestNewDaprHandler(t *testing.T) {
	d := getTestDaprHandler()
	assert.NotNil(t, d)
}

func TestGetAppID(t *testing.T) {
	testDaprHandler := getTestDaprHandler()
	t.Run("WithValidId", func(t *testing.T) {
		// Arrange
		expected := "test_id"
		deployment := getDeployment(expected, "true")

		// Act
		got := testDaprHandler.getAppID(deployment)

		// Assert
		assert.Equal(t, expected, got)
	})

	t.Run("WithEmptyId", func(t *testing.T) {
		// Arrange
		expected := ""
		deployment := getDeployment(expected, "true")

		// Act
		got := testDaprHandler.getAppID(deployment)

		// Assert
		assert.Equal(t, expected, got)
	})
}

func TestIsAnnotatedForDapr(t *testing.T) {
	testDaprHandler := getTestDaprHandler()
	t.Run("Enabled", func(t *testing.T) {
		// Arrange
		expected := "true"
		deployment := getDeployment("test_id", expected)

		// Act
		got := testDaprHandler.isAnnotatedForDapr(deployment)

		// Assert
		assert.True(t, got)
	})

	t.Run("Disabled", func(t *testing.T) {
		// Arrange
		expected := "false"
		deployment := getDeployment("test_id", expected)

		// Act
		got := testDaprHandler.isAnnotatedForDapr(deployment)

		// Assert
		assert.False(t, got)
	})

	t.Run("Invalid", func(t *testing.T) {
		// Arrange
		expected := "0"
		deployment := getDeployment("test_id", expected)

		// Act
		got := testDaprHandler.isAnnotatedForDapr(deployment)

		// Assert
		assert.False(t, got)
	})
}

func TestDaprService(t *testing.T) {
	t.Run("invalid empty app id", func(t *testing.T) {
		d := getDeployment("", "true")
		err := getTestDaprHandler().ensureDaprServicePresent(t.Context(), "default", d)
		require.Error(t, err)
	})

	t.Run("invalid char app id", func(t *testing.T) {
		d := getDeployment("myapp@", "true")
		err := getTestDaprHandler().ensureDaprServicePresent(t.Context(), "default", d)
		require.Error(t, err)
	})
}

func TestCreateDaprServiceAppIDAndMetricsSettings(t *testing.T) {
	testDaprHandler := getTestDaprHandler()
	ctx := t.Context()
	myDaprService := types.NamespacedName{
		Namespace: "test",
		Name:      "test",
	}
	deployment := getDeployment("test", "true")
	deployment.GetTemplateAnnotations()[annotations.KeyMetricsPort] = "12345"

	service := testDaprHandler.createDaprServiceValues(ctx, myDaprService, deployment, "test")
	require.NotNil(t, service)
	assert.Equal(t, "test", service.Annotations[annotations.KeyAppID])
	assert.Equal(t, "true", service.Annotations["prometheus.io/scrape"])
	assert.Equal(t, "12345", service.Annotations["prometheus.io/port"])
	assert.Equal(t, "/", service.Annotations["prometheus.io/path"])

	deployment.GetTemplateAnnotations()[annotations.KeyEnableMetrics] = "false"

	service = testDaprHandler.createDaprServiceValues(ctx, myDaprService, deployment, "test")
	require.NotNil(t, service)
	assert.Equal(t, "test", service.Annotations[annotations.KeyAppID])
	assert.Empty(t, service.Annotations["prometheus.io/scrape"])
	assert.Empty(t, service.Annotations["prometheus.io/port"])
	assert.Empty(t, service.Annotations["prometheus.io/path"])
}

func TestCreateDaprServiceAppIDAndPortsOverride(t *testing.T) {
	testDaprHandler := getTestDaprHandler()
	ctx := t.Context()
	myDaprService := types.NamespacedName{
		Namespace: "test",
		Name:      "test",
	}
	deployment := getDeployment("test", "true")
	deployment.GetTemplateAnnotations()[annotations.KeyAPIGRPCPort] = "12345"
	deployment.GetTemplateAnnotations()[annotations.KeyInternalGRPCPort] = "12346"

	service := testDaprHandler.createDaprServiceValues(ctx, myDaprService, deployment, "test")
	require.NotNil(t, service)
	assert.Equal(t, "test", service.Annotations[annotations.KeyAppID])
	assert.Equal(t, int32(12345), service.Spec.Ports[1].Port)
	assert.Equal(t, intstr.FromInt(12345), service.Spec.Ports[1].TargetPort)
	assert.Equal(t, int32(12346), service.Spec.Ports[2].Port)
	assert.Equal(t, intstr.FromInt(12346), service.Spec.Ports[2].TargetPort)
}

func TestCreateDaprServiceAppProtocol(t *testing.T) {
	myDaprService := types.NamespacedName{
		Namespace: "test",
		Name:      "test",
	}

	appProtocols := func(t *testing.T, service *corev1.Service) []string {
		t.Helper()
		protocols := make([]string, 0, len(service.Spec.Ports))
		for _, port := range service.Spec.Ports {
			require.NotNil(t, port.AppProtocol)
			protocols = append(protocols, *port.AppProtocol)
		}
		return protocols
	}

	t.Run("mTLS disabled uses grpc for internal port", func(t *testing.T) {
		testDaprHandler := getTestDaprHandler()
		deployment := getDeployment("test", "true")

		service := testDaprHandler.createDaprServiceValues(t.Context(), myDaprService, deployment, "test")
		require.NotNil(t, service)
		assert.Equal(t, []string{"http", "grpc", "grpc", "http"}, appProtocols(t, service))
	})

	t.Run("mTLS enabled uses tls for internal port", func(t *testing.T) {
		testDaprHandler := &DaprHandler{mtlsEnabled: true}
		deployment := getDeployment("test", "true")

		service := testDaprHandler.createDaprServiceValues(t.Context(), myDaprService, deployment, "test")
		require.NotNil(t, service)
		assert.Equal(t, []string{"http", "grpc", "tls", "http"}, appProtocols(t, service))
	})
}

func TestCreateDaprServiceWithCustomAnnotations(t *testing.T) {
	testDaprHandler := getTestDaprHandler()
	ctx := t.Context()
	myDaprService := types.NamespacedName{
		Namespace: "test",
		Name:      "test",
	}

	t.Run("service annotations parsed from comma-separated format", func(t *testing.T) {
		deployment := getDeployment("test", "true")
		deployment.GetTemplateAnnotations()[annotations.KeySidecarSvcAnnotations] = "com.example.policy.app=example-app,com.example.policy.env=production,com.example.policy.team=platform"

		service := testDaprHandler.createDaprServiceValues(ctx, myDaprService, deployment, "test")

		require.NotNil(t, service)
		assert.Equal(t, "test", service.Annotations[annotations.KeyAppID])
		assert.Equal(t, "example-app", service.Annotations["com.example.policy.app"])
		assert.Equal(t, "production", service.Annotations["com.example.policy.env"])
		assert.Equal(t, "platform", service.Annotations["com.example.policy.team"])
	})

	t.Run("empty annotation value ignored", func(t *testing.T) {
		deployment := getDeployment("test", "true")
		deployment.GetTemplateAnnotations()[annotations.KeySidecarSvcAnnotations] = ""

		service := testDaprHandler.createDaprServiceValues(ctx, myDaprService, deployment, "test")

		require.NotNil(t, service)
		assert.Equal(t, "test", service.Annotations[annotations.KeyAppID])
	})

	t.Run("Malformed custom annotations", func(t *testing.T) {
		deployment := getDeployment("test", "true")

		deployment.GetTemplateAnnotations()[annotations.KeySidecarSvcAnnotations] = "badstring,valid=true,  spaces = trimmed  "

		service := testDaprHandler.createDaprServiceValues(ctx, myDaprService, deployment, "test")
		require.NotNil(t, service)

		assert.Equal(t, "true", service.Annotations["valid"])
		assert.Equal(t, "trimmed", service.Annotations["spaces"])
		_, exists := service.Annotations["badstring"]
		assert.False(t, exists, "Malformed annotation should be ignored")
	})

	t.Run("Reserved operator-managed annotation keys are rejected; others allowed", func(t *testing.T) {
		deployment := getDeployment("test", "true")

		deployment.GetTemplateAnnotations()[annotations.KeySidecarSvcAnnotations] = "valid=true,dapr.io/sneaky=attack,dapr.io/app-id=overridden,prometheus.io/scrape=false,prometheus.io/custom-extra=ok,custom.io/allowed=yes"

		service := testDaprHandler.createDaprServiceValues(ctx, myDaprService, deployment, "test")
		require.NotNil(t, service)

		assert.Equal(t, "true", service.Annotations["valid"])
		assert.Equal(t, "yes", service.Annotations["custom.io/allowed"])
		assert.Equal(t, "attack", service.Annotations["dapr.io/sneaky"])
		assert.Equal(t, "test", service.Annotations[annotations.KeyAppID])
		assert.Equal(t, "true", service.Annotations["prometheus.io/scrape"], "prometheus.io/scrape should be operator-managed")
		assert.Equal(t, "ok", service.Annotations["prometheus.io/custom-extra"])
	})
}

func TestPatchDaprService(t *testing.T) {
	testDaprHandler := getTestDaprHandler()

	s := runtime.NewScheme()
	err := scheme.AddToScheme(s)
	require.NoError(t, err)
	testDaprHandler.Scheme = s

	cli := fake.NewClientBuilder().WithScheme(s).Build()
	testDaprHandler.Client = cli

	ctx := t.Context()
	myDaprService := types.NamespacedName{
		Namespace: "test",
		Name:      "test",
	}
	deployment := getDeployment("test", "true")

	err = testDaprHandler.createDaprService(ctx, myDaprService, deployment)
	require.NoError(t, err)
	var actualService corev1.Service
	err = cli.Get(ctx, myDaprService, &actualService)
	require.NoError(t, err)
	assert.Equal(t, "test", actualService.Annotations[annotations.KeyAppID])
	assert.Equal(t, "true", actualService.Annotations["prometheus.io/scrape"])
	assert.Equal(t, "/", actualService.Annotations["prometheus.io/path"])
	assert.Len(t, actualService.OwnerReferences, 1)
	assert.Equal(t, "Deployment", actualService.OwnerReferences[0].Kind)
	assert.Equal(t, "app", actualService.OwnerReferences[0].Name)

	err = testDaprHandler.patchDaprService(ctx, myDaprService, deployment, actualService)
	require.NoError(t, err)
	err = cli.Get(ctx, myDaprService, &actualService)
	require.NoError(t, err)
	assert.Equal(t, "test", actualService.Annotations[annotations.KeyAppID])
	assert.Equal(t, "true", actualService.Annotations["prometheus.io/scrape"])
	assert.Equal(t, "/", actualService.Annotations["prometheus.io/path"])
	assert.Len(t, actualService.OwnerReferences, 1)
	assert.Equal(t, "Deployment", actualService.OwnerReferences[0].Kind)
	assert.Equal(t, "app", actualService.OwnerReferences[0].Name)
}

func TestEnsureDaprServiceAbsent(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))

	const (
		namespace = "test"
		ownerName = "app"
		appID     = "test"
	)

	controller := true
	ownerUID := types.UID("owner-uid")
	companionService := &corev1.Service{
		ObjectMeta: metaV1.ObjectMeta{
			Name:      "test-dapr",
			Namespace: namespace,
			Labels:    map[string]string{annotations.KeyEnabled: "true"},
			Annotations: map[string]string{
				annotations.KeyAppID: appID,
			},
			OwnerReferences: []metaV1.OwnerReference{
				{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       "Deployment",
					Name:       ownerName,
					UID:        ownerUID,
					Controller: &controller,
				},
			},
		},
	}
	otherOwnerService := companionService.DeepCopy()
	otherOwnerService.Name = "other-dapr"
	otherOwnerService.OwnerReferences[0].Name = "other-app"
	otherOwnerService.OwnerReferences[0].UID = types.UID("other-owner-uid")
	otherGroupService := companionService.DeepCopy()
	otherGroupService.Name = "other-group-dapr"
	otherGroupService.OwnerReferences[0].APIVersion = "example.com/v1"
	staleUIDService := companionService.DeepCopy()
	staleUIDService.Name = "stale-uid-dapr"
	staleUIDService.OwnerReferences[0].UID = types.UID("old-owner-uid")

	userService := &corev1.Service{
		ObjectMeta: metaV1.ObjectMeta{
			Name:      "application",
			Namespace: namespace,
		},
	}

	cli := fake.NewClientBuilder().WithScheme(s).WithObjects(companionService, otherOwnerService, otherGroupService, staleUIDService, userService).Build()
	testDaprHandler := getTestDaprHandler()
	testDaprHandler.Client = cli

	err := testDaprHandler.cleanupDaprServices(
		t.Context(),
		namespace,
		&appsv1.Deployment{ObjectMeta: metaV1.ObjectMeta{Name: ownerName, Namespace: namespace, UID: ownerUID}},
		"",
	)
	require.NoError(t, err)

	err = cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: companionService.Name}, &corev1.Service{})
	require.True(t, apierrors.IsNotFound(err))

	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: otherOwnerService.Name}, &corev1.Service{}))
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: otherGroupService.Name}, &corev1.Service{}))
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: staleUIDService.Name}, &corev1.Service{}))
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: userService.Name}, &corev1.Service{}))
}

func TestReconcileDeletesServiceWhenDaprDisabled(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))

	const namespace = "test"
	deploymentWrapper := getDeployment("test", "false")
	deployment := deploymentWrapper.GetObject().(*appsv1.Deployment)
	deployment.Namespace = namespace
	deployment.UID = types.UID("deployment-uid")

	controller := true
	companionService := &corev1.Service{
		ObjectMeta: metaV1.ObjectMeta{
			Name:      "test-dapr",
			Namespace: namespace,
			Labels:    map[string]string{annotations.KeyEnabled: "true"},
			Annotations: map[string]string{
				annotations.KeyAppID: "test",
			},
			OwnerReferences: []metaV1.OwnerReference{
				{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       "Deployment",
					Name:       deployment.Name,
					UID:        deployment.UID,
					Controller: &controller,
				},
			},
		},
	}

	cli := fake.NewClientBuilder().WithScheme(s).WithObjects(deployment, companionService).Build()
	handler := getTestDaprHandler()
	handler.Client = cli
	handler.Scheme = s
	reconciler := &Reconciler{
		DaprHandler: handler,
		newWrapper: func() ObjectWrapper {
			return &DeploymentWrapper{}
		},
	}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Namespace: namespace,
			Name:      deployment.Name,
		},
	})
	require.NoError(t, err)

	err = cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: companionService.Name}, &corev1.Service{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestReconcileAppIDChangeCreatesNewServiceBeforeRemovingOld(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))
	deploymentWrapper := getDeployment("new-app", "true")
	deployment := deploymentWrapper.GetObject().(*appsv1.Deployment)
	deployment.Namespace = "test"
	deployment.UID = types.UID("deployment-uid")
	oldService := getDaprCompanionService("test", "old-app-dapr", "old-app", "Deployment", deployment.Name, deployment.UID)
	otherService := getDaprCompanionService("test", "other-dapr", "other", "Deployment", "other-workload", types.UID("other-uid"))
	cli := fake.NewClientBuilder().WithScheme(s).WithObjects(deployment, oldService, otherService).Build()
	handler := getTestDaprHandler()
	handler.Client = cli
	handler.Scheme = s
	reconciler := &Reconciler{DaprHandler: handler, newWrapper: func() ObjectWrapper { return &DeploymentWrapper{} }}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: deployment.Name}})
	require.NoError(t, err)
	var newService corev1.Service
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: "test", Name: "new-app-dapr"}, &newService))
	require.Equal(t, deployment.UID, newService.OwnerReferences[0].UID)
	err = cli.Get(t.Context(), types.NamespacedName{Namespace: "test", Name: oldService.Name}, &corev1.Service{})
	require.True(t, apierrors.IsNotFound(err))
	require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: "test", Name: otherService.Name}, &corev1.Service{}))
}

type failingServiceDeleteClient struct {
	client.Client
	failedName string
}

func (c *failingServiceDeleteClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if obj.GetName() == c.failedName {
		return fmt.Errorf("injected delete failure")
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestCleanupAttemptsRemainingServicesAfterDeleteError(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))
	workload := &appsv1.Deployment{ObjectMeta: metaV1.ObjectMeta{Name: "app", Namespace: "test", UID: types.UID("owner-uid")}}
	first := getDaprCompanionService("test", "a-dapr", "a", "Deployment", workload.Name, workload.UID)
	second := getDaprCompanionService("test", "b-dapr", "b", "Deployment", workload.Name, workload.UID)
	base := fake.NewClientBuilder().WithScheme(s).WithObjects(first, second).Build()
	handler := getTestDaprHandler()
	handler.Client = &failingServiceDeleteClient{Client: base, failedName: first.Name}
	err := handler.cleanupDaprServices(t.Context(), "test", workload, "")
	require.ErrorContains(t, err, "injected delete failure")
	require.NoError(t, base.Get(t.Context(), types.NamespacedName{Namespace: "test", Name: first.Name}, &corev1.Service{}))
	err = base.Get(t.Context(), types.NamespacedName{Namespace: "test", Name: second.Name}, &corev1.Service{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestReconcileLeavesServiceForGarbageCollectorWhenDeploymentDeleting(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))

	const namespace = "test"
	deploymentWrapper := getDeployment("test", "true")
	deployment := deploymentWrapper.GetObject().(*appsv1.Deployment)
	deployment.Namespace = namespace
	deployment.UID = types.UID("deployment-uid")
	now := metaV1.Now()
	deployment.DeletionTimestamp = &now
	deployment.Finalizers = []string{"test.dapr.io/finalizer"}

	companionService := getDaprCompanionService(namespace, "test-dapr", "test", "Deployment", deployment.Name, deployment.UID)

	cli := fake.NewClientBuilder().WithScheme(s).WithObjects(deployment, companionService).Build()
	handler := getTestDaprHandler()
	handler.Client = cli
	handler.Scheme = s
	reconciler := &Reconciler{
		DaprHandler: handler,
		newWrapper: func() ObjectWrapper {
			return &DeploymentWrapper{}
		},
	}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Namespace: namespace,
			Name:      deployment.Name,
		},
	})
	require.NoError(t, err)

	err = cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: companionService.Name}, &corev1.Service{})
	require.NoError(t, err)
}

func TestReconcileLeavesServiceForGarbageCollectorWhenDeploymentAlreadyDeleted(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))

	const (
		namespace = "test"
		ownerName = "app"
		appID     = "test"
	)
	companionService := getDaprCompanionService(namespace, "test-dapr", appID, "Deployment", ownerName, types.UID("old-deployment-uid"))

	cli := fake.NewClientBuilder().WithScheme(s).WithObjects(companionService).Build()
	handler := getTestDaprHandler()
	handler.Client = cli
	handler.Scheme = s
	reconciler := &Reconciler{
		DaprHandler: handler,
		newWrapper: func() ObjectWrapper {
			return &DeploymentWrapper{}
		},
	}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Namespace: namespace,
			Name:      ownerName,
		},
	})
	require.NoError(t, err)

	err = cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: companionService.Name}, &corev1.Service{})
	require.NoError(t, err)
}

func TestReconcileSkipsCompanionServiceAlreadyDeleting(t *testing.T) {
	for _, workloadExists := range []bool{true, false} {
		t.Run(fmt.Sprintf("workloadExists=%t", workloadExists), func(t *testing.T) {
			s := runtime.NewScheme()
			require.NoError(t, scheme.AddToScheme(s))
			const namespace = "test"
			deploymentWrapper := getDeployment("test", "false")
			deployment := deploymentWrapper.GetObject().(*appsv1.Deployment)
			deployment.Namespace = namespace
			deployment.UID = types.UID("deployment-uid")
			service := getDaprCompanionService(namespace, "test-dapr", "test", "Deployment", deployment.Name, deployment.UID)
			now := metaV1.Now()
			service.DeletionTimestamp = &now
			service.Finalizers = []string{"test.dapr.io/finalizer"}

			builder := fake.NewClientBuilder().WithScheme(s).WithObjects(service)
			if workloadExists {
				builder = builder.WithObjects(deployment)
			}
			cli := builder.Build()
			handler := getTestDaprHandler()
			handler.Client = cli
			handler.Scheme = s
			reconciler := &Reconciler{DaprHandler: handler, newWrapper: func() ObjectWrapper { return &DeploymentWrapper{} }}
			request := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: deployment.Name}}
			_, err := reconciler.Reconcile(t.Context(), request)
			require.NoError(t, err)
			var remaining corev1.Service
			require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: service.Name}, &remaining))
			require.NotNil(t, remaining.DeletionTimestamp)
		})
	}
}

func TestReconcileCreatesServiceWhenManuallyDeletedFromDaprEnabledDeployment(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))

	const namespace = "test"
	deploymentWrapper := getDeployment("test", "true")
	deployment := deploymentWrapper.GetObject().(*appsv1.Deployment)
	deployment.Namespace = namespace
	deployment.UID = types.UID("deployment-uid")

	cli := fake.NewClientBuilder().WithScheme(s).WithObjects(deployment).Build()
	handler := getTestDaprHandler()
	handler.Client = cli
	handler.Scheme = s
	reconciler := &Reconciler{
		DaprHandler: handler,
		newWrapper: func() ObjectWrapper {
			return &DeploymentWrapper{}
		},
	}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Namespace: namespace,
			Name:      deployment.Name,
		},
	})
	require.NoError(t, err)

	var recreated corev1.Service
	err = cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: "test-dapr"}, &recreated)
	require.NoError(t, err)
	require.Equal(t, "test", recreated.Annotations[annotations.KeyAppID])
	require.Len(t, recreated.OwnerReferences, 1)
	require.Equal(t, deployment.Name, recreated.OwnerReferences[0].Name)
	require.Equal(t, deployment.UID, recreated.OwnerReferences[0].UID)
}

func TestEnsureDaprServicePresentRejectsOtherOwners(t *testing.T) {
	controller := true
	for _, tc := range []struct {
		name  string
		owner *metaV1.OwnerReference
	}{
		{name: "no owner"},
		{name: "different workload", owner: &metaV1.OwnerReference{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: "Deployment", Name: "other", UID: types.UID("other-uid"), Controller: &controller}},
		{name: "same name different UID", owner: &metaV1.OwnerReference{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: "Deployment", Name: "app", UID: types.UID("old-uid"), Controller: &controller}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := runtime.NewScheme()
			require.NoError(t, scheme.AddToScheme(s))
			deployment := getDeployment("test", "true")
			workload := deployment.GetObject().(*appsv1.Deployment)
			workload.Name = "app"
			workload.Namespace = "test"
			workload.UID = types.UID("current-uid")
			service := &corev1.Service{ObjectMeta: metaV1.ObjectMeta{Name: "test-dapr", Namespace: "test", Labels: map[string]string{"user": "keep"}}}
			if tc.owner != nil {
				service.OwnerReferences = []metaV1.OwnerReference{*tc.owner}
			}
			cli := fake.NewClientBuilder().WithScheme(s).WithObjects(service).Build()
			handler := getTestDaprHandler()
			handler.Client = cli
			handler.Scheme = s
			err := handler.ensureDaprServicePresent(t.Context(), "test", deployment)
			require.ErrorContains(t, err, "not owned by workload")
			var unchanged corev1.Service
			require.NoError(t, cli.Get(t.Context(), types.NamespacedName{Namespace: "test", Name: service.Name}, &unchanged))
			require.Equal(t, "keep", unchanged.Labels["user"])
			require.Equal(t, service.OwnerReferences, unchanged.OwnerReferences)
		})
	}
}

func TestReconcileDisabledDeploymentWithManuallyDeletedServiceIsNoOp(t *testing.T) {
	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))

	const namespace = "test"
	deploymentWrapper := getDeployment("test", "false")
	deployment := deploymentWrapper.GetObject().(*appsv1.Deployment)
	deployment.Namespace = namespace
	deployment.UID = types.UID("deployment-uid")

	cli := fake.NewClientBuilder().WithScheme(s).WithObjects(deployment).Build()
	handler := getTestDaprHandler()
	handler.Client = cli
	handler.Scheme = s
	reconciler := &Reconciler{
		DaprHandler: handler,
		newWrapper: func() ObjectWrapper {
			return &DeploymentWrapper{}
		},
	}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{
		NamespacedName: types.NamespacedName{
			Namespace: namespace,
			Name:      deployment.Name,
		},
	})
	require.NoError(t, err)

	err = cli.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: "test-dapr"}, &corev1.Service{})
	require.True(t, apierrors.IsNotFound(err))
}

func getDaprCompanionService(namespace, name, appID, ownerKind, ownerName string, ownerUID types.UID) *corev1.Service {
	controller := true
	return &corev1.Service{
		ObjectMeta: metaV1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{annotations.KeyEnabled: "true"},
			Annotations: map[string]string{
				annotations.KeyAppID: appID,
			},
			OwnerReferences: []metaV1.OwnerReference{
				{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       ownerKind,
					Name:       ownerName,
					UID:        ownerUID,
					Controller: &controller,
				},
			},
		},
	}
}

func TestGetGRPCPort(t *testing.T) {
	testDaprHandler := getTestDaprHandler()
	t.Run("GRPC port override", func(t *testing.T) {
		// Arrange
		grpcPort := "12345"
		deployment := getDeploymentWithGRPCPortAnnotation("test_id", "true", &grpcPort, nil)

		// Act
		p := testDaprHandler.getGRPCPort(deployment)

		// Assert
		assert.Equal(t, int32(12345), p)
	})
	t.Run("invalid GRPC port override", func(t *testing.T) {
		// Arrange
		grpcPort := "XXXX"
		deployment := getDeploymentWithGRPCPortAnnotation("test_id", "true", &grpcPort, nil)

		// Act
		p := testDaprHandler.getGRPCPort(deployment)

		// Assert
		assert.Equal(t, int32(daprSidecarDefaultAPIGRPCPort), p)
	})
	t.Run("no GRPC port override", func(t *testing.T) {
		// Arrange
		deployment := getDeployment("test_id", "true")

		// Act
		p := testDaprHandler.getGRPCPort(deployment)

		// Assert
		assert.Equal(t, int32(daprSidecarDefaultAPIGRPCPort), p)
	})
}

func TestGetInternalGRPCPort(t *testing.T) {
	testDaprHandler := getTestDaprHandler()
	t.Run("Internal GRPC port override", func(t *testing.T) {
		// Arrange
		grpcPort := "12345"
		deployment := getDeploymentWithGRPCPortAnnotation("test_id", "true", nil, &grpcPort)

		// Act
		p := testDaprHandler.getInternalGRPCPort(deployment)

		// Assert
		assert.Equal(t, int32(12345), p)
	})
	t.Run("invalid Internal GRPC port override", func(t *testing.T) {
		// Arrange
		grpcPort := "XXXX"
		deployment := getDeploymentWithGRPCPortAnnotation("test_id", "true", nil, &grpcPort)

		// Act
		p := testDaprHandler.getInternalGRPCPort(deployment)

		// Assert
		assert.Equal(t, int32(daprSidecarDefaultInternalGRPCPort), p)
	})
	t.Run("no Internal GRPC port override", func(t *testing.T) {
		// Arrange
		deployment := getDeployment("test_id", "true")

		// Act
		p := testDaprHandler.getInternalGRPCPort(deployment)

		// Assert
		assert.Equal(t, int32(daprSidecarDefaultInternalGRPCPort), p)
	})
}

func TestGetMetricsPort(t *testing.T) {
	testDaprHandler := getTestDaprHandler()
	t.Run("metrics port override", func(t *testing.T) {
		// Arrange
		deployment := getDeploymentWithMetricsPortAnnotation("test_id", "true", "5050")

		// Act
		p := testDaprHandler.getMetricsPort(deployment)

		// Assert
		assert.Equal(t, int32(5050), p)
	})
	t.Run("invalid metrics port override", func(t *testing.T) {
		// Arrange
		deployment := getDeploymentWithMetricsPortAnnotation("test_id", "true", "abc")

		// Act
		p := testDaprHandler.getMetricsPort(deployment)

		// Assert
		assert.Equal(t, int32(defaultMetricsPort), p)
	})
	t.Run("no metrics port override", func(t *testing.T) {
		// Arrange
		deployment := getDeployment("test_id", "true")

		// Act
		p := testDaprHandler.getMetricsPort(deployment)

		// Assert
		assert.Equal(t, int32(defaultMetricsPort), p)
	})
}

func TestWrapper(t *testing.T) {
	deploymentWrapper := getDeployment("test_id", "true")
	statefulsetWrapper := getStatefulSet("test_id", "true")
	rolloutWrapper := getRollout("test_id", "true")

	t.Run("get match label from wrapper", func(t *testing.T) {
		assert.Equal(t, "test", deploymentWrapper.GetMatchLabels()["app"])
		assert.Equal(t, "test", statefulsetWrapper.GetMatchLabels()["app"])
		assert.Equal(t, "test", rolloutWrapper.GetMatchLabels()["app"])
	})

	t.Run("get annotations from wrapper", func(t *testing.T) {
		assert.Equal(t, "test_id", deploymentWrapper.GetTemplateAnnotations()[annotations.KeyAppID])
		assert.Equal(t, "test_id", statefulsetWrapper.GetTemplateAnnotations()[annotations.KeyAppID])
		assert.Equal(t, "test_id", rolloutWrapper.GetTemplateAnnotations()[annotations.KeyAppID])
	})

	t.Run("get object from wrapper", func(t *testing.T) {
		assert.Equal(t, reflect.TypeOf(deploymentWrapper.GetObject()), reflect.TypeFor[*appsv1.Deployment]())
		assert.Equal(t, reflect.TypeOf(statefulsetWrapper.GetObject()), reflect.TypeFor[*appsv1.StatefulSet]())
		assert.Equal(t, reflect.TypeOf(rolloutWrapper.GetObject()), reflect.TypeFor[*argov1alpha1.Rollout]())
		assert.NotEqual(t, reflect.TypeOf(statefulsetWrapper.GetObject()), reflect.TypeFor[*appsv1.Deployment]())
		assert.NotEqual(t, reflect.TypeOf(deploymentWrapper.GetObject()), reflect.TypeFor[*appsv1.StatefulSet]())
		assert.NotEqual(t, reflect.TypeOf(rolloutWrapper.GetObject()), reflect.TypeFor[*appsv1.Deployment]())
	})
}

func TestInit(t *testing.T) {
	mgr := dapr_testing.NewMockManager()

	_ = scheme.AddToScheme(mgr.GetScheme())
	_ = argov1alpha1.AddToScheme(mgr.GetScheme())

	handler := NewDaprHandlerWithOptions(mgr, &Options{
		ArgoRolloutServiceReconcilerEnabled: true,
	})

	t.Run("test init dapr handler", func(t *testing.T) {
		assert.NotNil(t, handler)

		err := handler.Init(t.Context())

		require.NoError(t, err)

		assert.Len(t, mgr.GetRunnables(), 3)

		srv := &corev1.Service{}
		val := mgr.GetIndexerFunc(&corev1.Service{})(srv)
		assert.Nil(t, val)

		trueA := true
		srv = &corev1.Service{
			ObjectMeta: metaV1.ObjectMeta{
				OwnerReferences: []metaV1.OwnerReference{
					{
						Name:       "TestName",
						Controller: &trueA,
						APIVersion: "apps/v1",
						Kind:       "Deployment",
					},
				},
			},
		}

		val = mgr.GetIndexerFunc(&corev1.Service{})(srv)
		assert.Equal(t, []string{"TestName"}, val)
	})

	t.Run("test wrapper", func(t *testing.T) {
		deploymentCtl := mgr.GetRunnables()[0]
		statefulsetCtl := mgr.GetRunnables()[1]
		rolloutCtl := mgr.GetRunnables()[2]

		// the runnable is sigs.k8s.io/controller-runtime/pkg/internal/controller.Controller
		reconciler := reflect.Indirect(reflect.ValueOf(deploymentCtl)).FieldByName("Do").Interface().(*Reconciler)

		wrapper := reconciler.newWrapper()

		assert.NotNil(t, wrapper)

		assert.Equal(t, reflect.TypeFor[*appsv1.Deployment](), reflect.TypeOf(wrapper.GetObject()))

		reconciler = reflect.Indirect(reflect.ValueOf(statefulsetCtl)).FieldByName("Do").Interface().(*Reconciler)

		wrapper = reconciler.newWrapper()

		assert.NotNil(t, wrapper)

		assert.Equal(t, reflect.TypeFor[*appsv1.StatefulSet](), reflect.TypeOf(wrapper.GetObject()))

		reconciler = reflect.Indirect(reflect.ValueOf(rolloutCtl)).FieldByName("Do").Interface().(*Reconciler)

		wrapper = reconciler.newWrapper()

		assert.NotNil(t, wrapper)

		assert.Equal(t, reflect.TypeFor[*argov1alpha1.Rollout](), reflect.TypeOf(wrapper.GetObject()))
	})
}

func getDeploymentWithMetricsPortAnnotation(daprID string, daprEnabled string, metricsPort string) ObjectWrapper {
	d := getDeployment(daprID, daprEnabled)
	d.GetTemplateAnnotations()[annotations.KeyMetricsPort] = metricsPort
	return d
}

func getDeploymentWithGRPCPortAnnotation(daprID string, daprEnabled string, grpcPort *string, internalGRPCPort *string) ObjectWrapper {
	d := getDeployment(daprID, daprEnabled)

	if grpcPort != nil {
		d.GetTemplateAnnotations()[annotations.KeyAPIGRPCPort] = *grpcPort
	}

	if internalGRPCPort != nil {
		d.GetTemplateAnnotations()[annotations.KeyInternalGRPCPort] = *internalGRPCPort
	}
	return d
}

func getDeployment(appID string, daprEnabled string) ObjectWrapper {
	return &DeploymentWrapper{testobjects.GetDeployment(appID, daprEnabled)}
}

func getStatefulSet(appID string, daprEnabled string) ObjectWrapper {
	return &StatefulSetWrapper{testobjects.GetStatefulSet(appID, daprEnabled)}
}

func getRollout(appID string, daprEnabled string) ObjectWrapper {
	metadata := metaV1.ObjectMeta{
		Name:   "app",
		Labels: map[string]string{"app": "test_app"},
		Annotations: map[string]string{
			annotations.KeyAppID:         appID,
			annotations.KeyEnabled:       daprEnabled,
			annotations.KeyEnableMetrics: "true",
		},
	}

	podTemplateSpec := corev1.PodTemplateSpec{
		ObjectMeta: metadata,
	}

	rollout := argov1alpha1.Rollout{
		ObjectMeta: metaV1.ObjectMeta{
			Name: "app",
		},
		Spec: argov1alpha1.RolloutSpec{
			Template: podTemplateSpec,
			Selector: &metaV1.LabelSelector{
				MatchLabels: map[string]string{
					"app": "test",
				},
			},
		},
	}

	return &RolloutWrapper{
		rollout,
	}
}

func getTestDaprHandler() *DaprHandler {
	return &DaprHandler{}
}
