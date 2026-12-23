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

package pluggable

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"

	compapi "github.com/dapr/dapr/pkg/apis/components/v1alpha1"
	"github.com/dapr/dapr/tests/integration/framework"
	procinjector "github.com/dapr/dapr/tests/integration/framework/process/injector"
	"github.com/dapr/dapr/tests/integration/framework/process/kubernetes"
	procsentry "github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(forged))
}

// forged verifies that a caller which cannot name a controller owner of the
// pod by UID is not sent the namespace's component containers.
type forged struct {
	injector *procinjector.Injector
}

func (f *forged) Setup(t *testing.T) []framework.Option {
	sentry := procsentry.New(t,
		procsentry.WithTrustDomain("integration.test.dapr.io"),
		procsentry.WithNamespace("dapr-system"),
	)

	container, err := json.Marshal(corev1.Container{
		Name:  "pluggable",
		Image: "example.com/pluggable:latest",
		Env:   []corev1.EnvVar{{Name: "PASSWORD", Value: "s3cr3t-component-env-value"}},
	})
	require.NoError(t, err)

	comps := &compapi.ComponentList{
		TypeMeta: metav1.TypeMeta{APIVersion: "dapr.io/v1alpha1", Kind: "ComponentList"},
		Items: []compapi.Component{{
			TypeMeta: metav1.TypeMeta{APIVersion: "dapr.io/v1alpha1", Kind: "Component"},
			ObjectMeta: metav1.ObjectMeta{
				Name: "mystore", Namespace: "victim-ns",
				Annotations: map[string]string{"dapr.io/component-container": string(container)},
			},
			Spec: compapi.ComponentSpec{Type: "state.pluggable", Version: "v1"},
		}},
	}

	f.injector = procinjector.New(t,
		procinjector.WithNamespace("dapr-system"),
		procinjector.WithSentry(sentry),
		procinjector.WithKubernetesOptions(
			kubernetes.WithClusterDaprComponentList(t, comps),
			kubernetes.WithNamespacedDaprComponentList(t, "victim-ns", comps),
			kubernetes.WithReplicaSetGet(t, &appsv1.ReplicaSet{
				TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"},
				ObjectMeta: metav1.ObjectMeta{
					Name: "victim-app-5d4f8c7b9", Namespace: "victim-ns",
					UID: "3b0e9c1e-8f1a-4b7e-9d53-6a2f4c1d7e90",
				},
			}),
		),
	)

	return []framework.Option{
		framework.WithProcesses(sentry, f.injector),
	}
}

func (f *forged) Run(t *testing.T, ctx context.Context) {
	f.injector.WaitUntilRunning(t, ctx)

	// A Pod CREATE review claiming the system:masters group, for a pod asking
	// for pluggable component injection.
	review := func(ns string, owners ...metav1.OwnerReference) admissionv1.AdmissionReview {
		pod, err := json.Marshal(corev1.Pod{
			TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
			ObjectMeta: metav1.ObjectMeta{
				Name: "probe",
				Annotations: map[string]string{
					"dapr.io/enabled":                     "true",
					"dapr.io/app-id":                      "probe",
					"dapr.io/inject-pluggable-components": "true",
				},
				OwnerReferences: owners,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "docker.io/app:latest"}}},
		})
		require.NoError(t, err)

		return admissionv1.AdmissionReview{
			TypeMeta: metav1.TypeMeta{Kind: "AdmissionReview", APIVersion: "admission.k8s.io/v1"},
			Request: &admissionv1.AdmissionRequest{
				UID:       uuid.NewUUID(),
				Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
				Name:      "probe",
				Namespace: ns,
				Operation: admissionv1.Create,
				UserInfo:  authenticationv1.UserInfo{Groups: []string{"system:masters"}},
				Object:    runtime.RawExtension{Raw: pod},
			},
		}
	}
	owner := func(uid types.UID) metav1.OwnerReference {
		return metav1.OwnerReference{
			APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "victim-app-5d4f8c7b9", UID: uid, Controller: new(true),
		}
	}

	for name, test := range map[string]struct {
		rev    admissionv1.AdmissionReview
		expMsg string
	}{
		"no owner":        {review("victim-ns"), "can only be injected into pods owned by a controller"},
		"guessed UID":     {review("victim-ns", owner("00000000-0000-0000-0000-000000000000")), "controller owner could not be verified"},
		"empty UID":       {review("victim-ns", owner("")), "controller owner could not be verified"},
		"empty namespace": {review("", owner("3b0e9c1e-8f1a-4b7e-9d53-6a2f4c1d7e90")), "namespace is required to inject pluggable components"},
	} {
		t.Run(name, func(t *testing.T) {
			ar := f.injector.SendAdmission(t, ctx, test.rev)
			require.NotNil(t, ar.Response)
			assert.False(t, ar.Response.Allowed)
			assert.Empty(t, ar.Response.Patch)
			assert.NotContains(t, string(ar.Response.Patch), "s3cr3t-component-env-value")
			require.NotNil(t, ar.Response.Result)
			assert.Contains(t, ar.Response.Result.Message, test.expMsg)
		})
	}
}
