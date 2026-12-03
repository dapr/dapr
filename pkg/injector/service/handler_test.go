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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"

	"github.com/dapr/dapr/pkg/client/clientset/versioned/fake"
	"github.com/dapr/dapr/pkg/healthz"
)

func TestHandleRequest(t *testing.T) {
	authID := "test-auth-id"

	i, err := NewInjector(Options{
		AuthUIDs: []string{authID},
		Config: Config{
			SidecarImage:                      "test-image",
			Namespace:                         "test-ns",
			ControlPlaneTrustDomain:           "test-trust-domain",
			AllowedServiceAccountsPrefixNames: "vc-proj*:sa-dev*,vc-all-allowed*:*",
		},
		DaprClient: fake.NewSimpleClientset(),
		KubeClient: kubernetesfake.NewSimpleClientset(),
		Healthz:    healthz.New(),
	})

	require.NoError(t, err)
	injector := i.(*injector)
	injector.currentTrustAnchors = func(context.Context) ([]byte, error) {
		return nil, nil
	}

	podBytes, _ := json.Marshal(corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Pod",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-app",
			Namespace:         "default",
			CreationTimestamp: metav1.Time{Time: time.Now()},
			Labels: map[string]string{
				"app": "test-app",
			},
			Annotations: map[string]string{
				"dapr.io/enabled":  "true",
				"dapr.io/app-id":   "test-app",
				"dapr.io/app-port": "3000",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "main",
					Image: "docker.io/app:latest",
				},
			},
		},
	})

	testCases := []struct {
		testName         string
		request          admissionv1.AdmissionReview
		contentType      string
		expectStatusCode int
		expectPatched    bool
	}{
		{
			"TestSidecarInjectSuccess",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Groups: []string{systemGroup},
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			true,
		},
		{
			"TestSidecarInjectWrongContentType",
			admissionv1.AdmissionReview{},
			runtime.ContentTypeYAML,
			http.StatusUnsupportedMediaType,
			true,
		},
		{
			"TestSidecarInjectInvalidKind",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Deployment"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Groups: []string{systemGroup},
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			false,
		},
		{
			"TestSidecarInjectGroupsNotContains",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Groups: []string{"system:kubelet"},
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			false,
		},
		{
			"TestSidecarInjectUIDContains",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						UID: authID,
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			true,
		},
		{
			"TestSidecarInjectUIDNotContains",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						UID: "auth-id-123",
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			false,
		},
		{
			"TestSidecarInjectEmptyPod",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Groups: []string{systemGroup},
					},
					Object: runtime.RawExtension{Raw: nil},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			false,
		},
		{
			"TestSidecarInjectUserInfoMatchesServiceAccountPrefix",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Username: "system:serviceaccount:vc-project-star:sa-dev-team-usa",
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			true,
		},
		{
			"TestSidecarInjectUserInfoMatchesAllAllowedServiceAccountPrefix",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Username: "system:serviceaccount:vc-all-allowed-project:dapr",
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			true,
		},
		{
			"TestSidecarInjectDefaultServiceAccountMatchesByName",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Username: "system:serviceaccount:kube-system:deployment-controller",
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			true,
		},
		{
			"TestSidecarInjectDefaultServiceAccountNearMissDenied",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Username: "system:serviceaccount:kube-system:deployment-controller-extra",
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			false,
		},
		{
			"TestSidecarInjectUserInfoNotMatchesServiceAccountPrefix",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Username: "system:serviceaccount:vc-bad-project-star:sa-dev-team-usa",
					},
					Object: runtime.RawExtension{Raw: podBytes},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			false,
		},
		{
			"TestSidecarInjectNonDaprPodUnauthorizedServiceAccount",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "non-dapr-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Username: "system:serviceaccount:other-ns:other-sa",
					},
					Object: runtime.RawExtension{Raw: func() []byte {
						var pod corev1.Pod
						json.Unmarshal(podBytes, &pod)
						pod.Name = "non-dapr-app"
						pod.Labels["app"] = "non-dapr-app"
						delete(pod.Annotations, "dapr.io/enabled")
						delete(pod.Annotations, "dapr.io/app-id")
						delete(pod.Annotations, "dapr.io/app-port")
						b, _ := json.Marshal(pod)
						return b
					}()},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			false,
		},
		{
			"TestSidecarInjectNonDaprPod",
			admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "non-dapr-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo: authenticationv1.UserInfo{
						Groups: []string{systemGroup},
					},
					Object: runtime.RawExtension{Raw: func() []byte {
						var pod corev1.Pod
						json.Unmarshal(podBytes, &pod)
						pod.Name = "non-dapr-app"
						pod.Labels["app"] = "non-dapr-app"
						// Remove Dapr annotations (dapr not enabled)
						delete(pod.Annotations, "dapr.io/enabled")
						delete(pod.Annotations, "dapr.io/app-id")
						delete(pod.Annotations, "dapr.io/app-port")
						nonDaprPodBytes, _ := json.Marshal(pod)
						return nonDaprPodBytes
					}()},
				},
			},
			runtime.ContentTypeJSON,
			http.StatusOK,
			false,
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(injector.handleRequest))
	defer ts.Close()

	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			requestBytes, err := json.Marshal(tc.request)
			require.NoError(t, err)

			resp, err := http.Post(ts.URL, tc.contentType, bytes.NewBuffer(requestBytes))
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tc.expectStatusCode, resp.StatusCode)

			if resp.StatusCode == http.StatusOK {
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)

				var ar admissionv1.AdmissionReview
				err = json.Unmarshal(body, &ar)
				require.NoError(t, err)

				assert.Equal(t, tc.expectPatched, len(ar.Response.Patch) > 0)
			}
		})
	}
}

// The webhook only ever receives JSON from the API server. A YAML body sent
// with a JSON Content-Type must not be sniffed and decoded as YAML, since YAML
// aliases expand without bound and can exhaust the injector's memory.
func TestHandleRequestRejectsYAMLBody(t *testing.T) {
	i, err := NewInjector(Options{
		Config: Config{
			SidecarImage:            "test-image",
			Namespace:               "test-ns",
			ControlPlaneTrustDomain: "test-trust-domain",
		},
		DaprClient: fake.NewSimpleClientset(),
		KubeClient: kubernetesfake.NewSimpleClientset(),
		Healthz:    healthz.New(),
	})
	require.NoError(t, err)
	injector := i.(*injector)

	ts := httptest.NewServer(http.HandlerFunc(injector.handleRequest))
	defer ts.Close()

	yamlReview := `apiVersion: admission.k8s.io/v1
kind: AdmissionReview
request:
  uid: 00000000-0000-0000-0000-000000000001
  kind: {group: "", version: v1, kind: Pod}
  operation: CREATE
  userInfo: {groups: ["` + systemGroup + `"]}
  object: {apiVersion: v1, kind: Pod, metadata: {name: test-app}}
anchored: &a "` + strings.Repeat("x", 1024) + `"
copies: [` + strings.Repeat("*a,", 64) + `]
`

	resp, err := http.Post(ts.URL, runtime.ContentTypeJSON, strings.NewReader(yamlReview))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var ar admissionv1.AdmissionReview
	require.NoError(t, json.Unmarshal(body, &ar))
	require.NotNil(t, ar.Response)
	assert.False(t, ar.Response.Allowed)
	require.NotNil(t, ar.Response.Result)
	assert.Contains(t, ar.Response.Result.Message, "json parse error")
}

func TestHandleRequestWithAllowedServiceAccountsByName(t *testing.T) {
	i, err := NewInjector(Options{
		Config: Config{
			SidecarImage:            "test-image",
			Namespace:               "test-ns",
			ControlPlaneTrustDomain: "test-trust-domain",
			AllowedServiceAccounts:  "custom-ns:custom-sa",
		},
		DaprClient: fake.NewSimpleClientset(),
		KubeClient: kubernetesfake.NewSimpleClientset(),
		Healthz:    healthz.New(),
	})
	require.NoError(t, err)

	injector := i.(*injector)
	injector.currentTrustAnchors = func(context.Context) ([]byte, error) {
		return nil, nil
	}

	podBytes, _ := json.Marshal(corev1.Pod{
		TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-app", Namespace: "default",
			CreationTimestamp: metav1.Time{Time: time.Now()},
			Labels:            map[string]string{"app": "test-app"},
			Annotations: map[string]string{
				"dapr.io/enabled":  "true",
				"dapr.io/app-id":   "test-app",
				"dapr.io/app-port": "3000",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "docker.io/app:latest"}},
		},
	})

	testCases := []struct {
		testName      string
		username      string
		expectPatched bool
	}{
		{
			"ConfiguredExactServiceAccountAllowed",
			"system:serviceaccount:custom-ns:custom-sa",
			true,
		},
		{
			"ConfiguredExactServiceAccountWrongNameDenied",
			"system:serviceaccount:custom-ns:other-sa",
			false,
		},
		{
			"ConfiguredExactServiceAccountWrongNamespaceDenied",
			"system:serviceaccount:other-ns:custom-sa",
			false,
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(injector.handleRequest))
	t.Cleanup(ts.Close)

	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			review := admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo:  authenticationv1.UserInfo{Username: tc.username},
					Object:    runtime.RawExtension{Raw: podBytes},
				},
			}
			requestBytes, err := json.Marshal(review)
			require.NoError(t, err)

			resp, err := http.Post(ts.URL, runtime.ContentTypeJSON, bytes.NewBuffer(requestBytes))
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusOK, resp.StatusCode)

			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			var ar admissionv1.AdmissionReview
			err = json.Unmarshal(body, &ar)
			require.NoError(t, err)

			assert.Equal(t, tc.expectPatched, len(ar.Response.Patch) > 0)
		})
	}
}

func TestHandleRequestWithGlobPatterns(t *testing.T) {
	i, err := NewInjector(Options{
		Config: Config{
			SidecarImage:            "test-image",
			Namespace:               "test-ns",
			ControlPlaneTrustDomain: "test-trust-domain",
			AllowedServiceAccounts:  "proj-*:sa-[dt]*,staging-?:*",
		},
		DaprClient: fake.NewSimpleClientset(),
		KubeClient: kubernetesfake.NewSimpleClientset(),
		Healthz:    healthz.New(),
	})
	require.NoError(t, err)

	injector := i.(*injector)
	injector.currentTrustAnchors = func(context.Context) ([]byte, error) {
		return nil, nil
	}

	podBytes, _ := json.Marshal(corev1.Pod{
		TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-app", Namespace: "default",
			CreationTimestamp: metav1.Time{Time: time.Now()},
			Labels:            map[string]string{"app": "test-app"},
			Annotations: map[string]string{
				"dapr.io/enabled":  "true",
				"dapr.io/app-id":   "test-app",
				"dapr.io/app-port": "3000",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "docker.io/app:latest"}},
		},
	})

	testCases := []struct {
		testName      string
		username      string
		expectPatched bool
	}{
		{
			"GlobMatchWildcardNamespaceAndCharClass",
			"system:serviceaccount:proj-alpha:sa-deploy",
			true,
		},
		{
			"GlobMatchWildcardNamespaceAndCharClassT",
			"system:serviceaccount:proj-beta:sa-test-runner",
			true,
		},
		{
			"GlobNoMatchCharClassMismatch",
			"system:serviceaccount:proj-alpha:sa-xyz",
			false,
		},
		{
			"GlobMatchSingleCharNamespace",
			"system:serviceaccount:staging-A:any-sa",
			true,
		},
		{
			"GlobNoMatchMultiCharNamespace",
			"system:serviceaccount:staging-AB:any-sa",
			false,
		},
		{
			"GlobNoMatchWrongNamespace",
			"system:serviceaccount:other-ns:sa-deploy",
			false,
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(injector.handleRequest))
	t.Cleanup(ts.Close)

	for _, tc := range testCases {
		t.Run(tc.testName, func(t *testing.T) {
			review := admissionv1.AdmissionReview{
				Request: &admissionv1.AdmissionRequest{
					UID:       uuid.NewUUID(),
					Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
					Name:      "test-app",
					Namespace: "test-ns",
					Operation: "CREATE",
					UserInfo:  authenticationv1.UserInfo{Username: tc.username},
					Object:    runtime.RawExtension{Raw: podBytes},
				},
			}
			requestBytes, err := json.Marshal(review)
			require.NoError(t, err)

			resp, err := http.Post(ts.URL, runtime.ContentTypeJSON, bytes.NewBuffer(requestBytes))
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusOK, resp.StatusCode)

			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			var ar admissionv1.AdmissionReview
			err = json.Unmarshal(body, &ar)
			require.NoError(t, err)

			assert.Equal(t, tc.expectPatched, len(ar.Response.Patch) > 0)
		})
	}
}

func TestHandleRequestBodyTooLarge(t *testing.T) {
	i, err := NewInjector(Options{
		Config: Config{
			SidecarImage:            "test-image",
			Namespace:               "test-ns",
			ControlPlaneTrustDomain: "test-trust-domain",
		},
		DaprClient: fake.NewSimpleClientset(),
		KubeClient: kubernetesfake.NewSimpleClientset(),
		Healthz:    healthz.New(),
	})
	require.NoError(t, err)
	injector := i.(*injector)

	ts := httptest.NewServer(http.HandlerFunc(injector.handleRequest))
	t.Cleanup(ts.Close)

	// One byte over the limit is rejected before the body is decoded.
	body := bytes.Repeat([]byte("A"), maxRequestBodyBytes+1)
	resp, err := http.Post(ts.URL, runtime.ContentTypeJSON, bytes.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)

	// An empty body is still a bad request.
	resp, err = http.Post(ts.URL, runtime.ContentTypeJSON, http.NoBody)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}
