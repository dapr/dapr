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

package injector

import (
	"context"
	"encoding/json"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"

	procinjector "github.com/dapr/dapr/tests/integration/framework/process/injector"
)

// buildPod returns a JSON-encoded pod with the given name and annotations.
func buildPod(name string, annotations map[string]string) []byte {
	return buildPodWithContainers(name, annotations, []corev1.Container{
		{Name: "main", Image: "docker.io/app:latest"},
	})
}

// buildPodWithContainers returns a JSON-encoded pod with custom containers.
func buildPodWithContainers(name string, annotations map[string]string, containers []corev1.Container) []byte {
	pod := corev1.Pod{
		TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "default",
			Annotations: annotations,
			Labels:      map[string]string{"app": name},
		},
		Spec: corev1.PodSpec{
			Containers: containers,
		},
	}
	b, _ := json.Marshal(pod)
	return b
}

// injectDaprd sends a CREATE admission review for a pod with the given
// annotations and returns the daprd container from the patched pod.
func injectDaprd(t *testing.T, ctx context.Context, inj *procinjector.Injector, annotations map[string]string) corev1.Container {
	t.Helper()

	podBytes := buildPod("dapr-app", annotations)
	review := admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{Kind: "AdmissionReview", APIVersion: "admission.k8s.io/v1"},
		Request: &admissionv1.AdmissionRequest{
			UID:       uuid.NewUUID(),
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
			Name:      "dapr-app",
			Namespace: "dapr-system",
			Operation: "CREATE",
			UserInfo:  authenticationv1.UserInfo{Groups: []string{"system:masters"}},
			Object:    runtime.RawExtension{Raw: podBytes},
		},
	}

	ar := inj.SendAdmission(t, ctx, review)
	require.NotNil(t, ar.Response)
	require.True(t, ar.Response.Allowed)
	require.NotEmpty(t, ar.Response.Patch, "should contain sidecar patch")

	patch, err := jsonpatch.DecodePatch(ar.Response.Patch)
	require.NoError(t, err)
	patched, err := patch.Apply(podBytes)
	require.NoError(t, err)

	var pod corev1.Pod
	require.NoError(t, json.Unmarshal(patched, &pod))

	for _, c := range pod.Spec.Containers {
		if c.Name == "daprd" {
			return c
		}
	}

	require.Fail(t, "patched pod has no daprd container")
	return corev1.Container{}
}
