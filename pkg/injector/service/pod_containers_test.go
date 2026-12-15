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

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"

	"github.com/dapr/dapr/pkg/client/clientset/versioned/fake"
)

func Test_getInjectedComponentContainers(t *testing.T) {
	i := &injector{daprClient: fake.NewSimpleClientset()}

	_, err := i.getInjectedComponentContainers("myapp", "")
	require.ErrorContains(t, err, "namespace is required")
}

func Test_verifyPodController(t *testing.T) {
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "ns1", UID: "real-uid"}
	}
	i := &injector{kubeClient: kubernetesfake.NewSimpleClientset(
		&appsv1.ReplicaSet{ObjectMeta: meta("rs")},
		&appsv1.StatefulSet{ObjectMeta: meta("sts")},
		&appsv1.DaemonSet{ObjectMeta: meta("ds")},
		&batchv1.Job{ObjectMeta: meta("job")},
		&corev1.ReplicationController{ObjectMeta: meta("rc")},
	)}

	podOwnedBy := func(apiVersion, kind, name string, uid types.UID, controller bool) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: apiVersion, Kind: kind, Name: name, UID: uid, Controller: &controller,
			}},
		}}
	}

	tests := map[string]struct {
		namespace string
		pod       *corev1.Pod
		expErr    bool
	}{
		"matching owner":         {"ns1", podOwnedBy("apps/v1", "ReplicaSet", "rs", "real-uid", true), false},
		"matching StatefulSet":   {"ns1", podOwnedBy("apps/v1", "StatefulSet", "sts", "real-uid", true), false},
		"matching DaemonSet":     {"ns1", podOwnedBy("apps/v1", "DaemonSet", "ds", "real-uid", true), false},
		"matching Job":           {"ns1", podOwnedBy("batch/v1", "Job", "job", "real-uid", true), false},
		"matching RC":            {"ns1", podOwnedBy("v1", "ReplicationController", "rc", "real-uid", true), false},
		"empty namespace":        {"", podOwnedBy("apps/v1", "ReplicaSet", "rs", "real-uid", true), true},
		"no owner":               {"ns1", &corev1.Pod{}, true},
		"owner not a controller": {"ns1", podOwnedBy("apps/v1", "ReplicaSet", "rs", "real-uid", false), true},
		"wrong UID":              {"ns1", podOwnedBy("apps/v1", "ReplicaSet", "rs", "guess", true), true},
		"empty UID":              {"ns1", podOwnedBy("apps/v1", "ReplicaSet", "rs", "", true), true},
		"owner does not exist":   {"ns1", podOwnedBy("apps/v1", "ReplicaSet", "other", "real-uid", true), true},
		"owner in other ns":      {"ns2", podOwnedBy("apps/v1", "ReplicaSet", "rs", "real-uid", true), true},
		"wrong kind for name":    {"ns1", podOwnedBy("apps/v1", "StatefulSet", "rs", "real-uid", true), true},
		"unsupported kind":       {"ns1", podOwnedBy("tekton.dev/v1", "TaskRun", "rs", "real-uid", true), true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := i.verifyPodController(t.Context(), test.namespace, test.pod)
			require.Equal(t, test.expErr, err != nil, "%v", err)
		})
	}
}
