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
	"fmt"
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

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	procinjector "github.com/dapr/dapr/tests/integration/framework/process/injector"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	procsentry "github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(volumeMountsMissing))
}

// volumeMountsMissing verifies that volume-mounts annotation entries naming
// volumes the pod does not have are reported in a single warning, and that
// the entries naming volumes the pod does have are still mounted.
type volumeMountsMissing struct {
	injector *procinjector.Injector
	logline  *logline.LogLine
}

func (v *volumeMountsMissing) Setup(t *testing.T) []framework.Option {
	v.logline = logline.New(t, logline.WithCaptureAll())
	sentry := procsentry.New(t,
		procsentry.WithTrustDomain("integration.test.dapr.io"),
		procsentry.WithNamespace("dapr-system"),
	)
	v.injector = procinjector.New(t,
		procinjector.WithNamespace("dapr-system"),
		procinjector.WithSentry(sentry),
		procinjector.WithExecOptions(
			exec.WithStdout(v.logline.Stdout()),
			exec.WithStderr(v.logline.Stderr()),
		),
	)
	return []framework.Option{
		framework.WithProcesses(v.logline, sentry, v.injector),
	}
}

func (v *volumeMountsMissing) Run(t *testing.T, ctx context.Context) {
	v.injector.WaitUntilRunning(t, ctx)

	mounts := make([]string, 0, 52)
	mounts = append(mounts, "present-ro:/mnt/present-ro")
	for i := range 50 {
		mounts = append(mounts, fmt.Sprintf("missing-%d:/mnt/missing-%d", i, i))
	}
	mounts = append(mounts, "present-ro2:/mnt/present-ro2")

	pod := corev1.Pod{
		TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "volmounts",
			Namespace: "default",
			Annotations: map[string]string{
				"dapr.io/enabled":          "true",
				"dapr.io/app-id":           "volmounts",
				"dapr.io/volume-mounts":    strings.Join(mounts, ","),
				"dapr.io/volume-mounts-rw": "present-rw:/mnt/present-rw,missing-rw:/mnt/missing-rw",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "docker.io/app:latest"}},
			Volumes: []corev1.Volume{
				{Name: "present-ro"}, {Name: "present-ro2"}, {Name: "present-rw"},
			},
		},
	}
	podBytes, err := json.Marshal(pod)
	require.NoError(t, err)

	ar := v.injector.SendAdmission(t, ctx, admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{Kind: "AdmissionReview", APIVersion: "admission.k8s.io/v1"},
		Request: &admissionv1.AdmissionRequest{
			UID:       uuid.NewUUID(),
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
			Name:      "volmounts",
			Namespace: "dapr-system",
			Operation: "CREATE",
			UserInfo:  authenticationv1.UserInfo{Groups: []string{"system:masters"}},
			Object:    runtime.RawExtension{Raw: podBytes},
		},
	})
	require.NotNil(t, ar.Response)
	require.True(t, ar.Response.Allowed)

	patch := string(ar.Response.Patch)
	assert.Contains(t, patch, `"mountPath":"/mnt/present-ro"`)
	assert.Contains(t, patch, `"mountPath":"/mnt/present-ro2"`)
	assert.Contains(t, patch, `"mountPath":"/mnt/present-rw"`)
	assert.NotContains(t, patch, "/mnt/missing-")

	// This line is logged after the response is written, so once it is
	// captured every warning for the request has been captured too.
	v.logline.EventuallyContains(t, "Sidecar injector succeeded injection for app 'volmounts'", time.Second*10, time.Millisecond*10)
	assert.Equal(t, 1, v.logline.Count("not present in pod volmounts, skipping"))
}
