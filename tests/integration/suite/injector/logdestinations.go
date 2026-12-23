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

	"github.com/dapr/dapr/tests/integration/framework"
	procinjector "github.com/dapr/dapr/tests/integration/framework/process/injector"
	procsentry "github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(logdestinations))
}

type logdestinations struct {
	injector *procinjector.Injector
}

func (l *logdestinations) Setup(t *testing.T) []framework.Option {
	sentry := procsentry.New(t,
		procsentry.WithTrustDomain("integration.test.dapr.io"),
		procsentry.WithNamespace("dapr-system"),
	)
	l.injector = procinjector.New(t,
		procinjector.WithNamespace("dapr-system"),
		procinjector.WithSentry(sentry),
	)
	return []framework.Option{framework.WithProcesses(sentry, l.injector)}
}

func (l *logdestinations) Run(t *testing.T, ctx context.Context) {
	l.injector.WaitUntilRunning(t, ctx)

	for _, tc := range []struct {
		name        string
		annotations map[string]string
		file        string
		outputs     string
	}{
		{name: "absent"},
		{name: "file", annotations: map[string]string{"dapr.io/log-file": "/var/log/dapr/app log.log"}, file: "/var/log/dapr/app log.log"},
		{name: "outputs", annotations: map[string]string{"dapr.io/log-outputs": "stdout,/var/log/dapr/app.log"}, outputs: "stdout,/var/log/dapr/app.log"},
		{name: "both", annotations: map[string]string{"dapr.io/log-file": "/var/log/dapr/app log.log", "dapr.io/log-outputs": "stdout,/var/log/dapr/app.log"}, file: "/var/log/dapr/app log.log", outputs: "stdout,/var/log/dapr/app.log"},
		{name: "literal environment reference", annotations: map[string]string{"dapr.io/log-file": "/var/log/$(SECRET)/app.log", "dapr.io/log-outputs": "stdout,/var/log/$(SECRET)/app.log"}, file: "/var/log/$$(SECRET)/app.log", outputs: "stdout,/var/log/$$(SECRET)/app.log"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			annotations := map[string]string{"dapr.io/enabled": "true", "dapr.io/app-id": "dapr-app"}
			for key, value := range tc.annotations {
				annotations[key] = value
			}
			args := l.daprdArgs(t, ctx, annotations)
			assertFlagValue(t, args, "--log-file", tc.file)
			assertFlagValue(t, args, "--log-outputs", tc.outputs)
		})
	}
}

func assertFlagValue(t *testing.T, args []string, flag, want string) {
	t.Helper()
	count := 0
	for i, arg := range args {
		if arg != flag {
			continue
		}
		count++
		require.NotEmpty(t, want, "unexpected flag %s", flag)
		require.Less(t, i+1, len(args), "missing value for %s", flag)
		require.Equal(t, want, args[i+1])
	}
	if want == "" {
		require.Zero(t, count, "unexpected flag %s", flag)
	} else {
		require.Equal(t, 1, count, "expected exactly one %s flag", flag)
	}
}

// daprdArgs applies the running injector's admission patch to a pod.
func (l *logdestinations) daprdArgs(t *testing.T, ctx context.Context, annotations map[string]string) []string {
	t.Helper()
	podBytes := buildPod("dapr-app", annotations)
	review := admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{Kind: "AdmissionReview", APIVersion: "admission.k8s.io/v1"},
		Request: &admissionv1.AdmissionRequest{
			UID:       uuid.NewUUID(),
			Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
			Name:      "dapr-app",
			Namespace: "dapr-system",
			Operation: "CREATE",
			UserInfo:  authenticationv1.UserInfo{Groups: []string{"system:masters"}},
			Object:    runtime.RawExtension{Raw: podBytes},
		},
	}
	ar := l.injector.SendAdmission(t, ctx, review)
	require.NotNil(t, ar.Response)
	require.True(t, ar.Response.Allowed)
	require.NotEmpty(t, ar.Response.Patch)
	patch, err := jsonpatch.DecodePatch(ar.Response.Patch)
	require.NoError(t, err)
	patched, err := patch.Apply(podBytes)
	require.NoError(t, err)
	var pod corev1.Pod
	require.NoError(t, json.Unmarshal(patched, &pod))
	for _, container := range pod.Spec.Containers {
		if container.Name == "daprd" {
			return container.Args
		}
	}
	require.FailNow(t, "patched pod has no daprd container")
	return nil
}
