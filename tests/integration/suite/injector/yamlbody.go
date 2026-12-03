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
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/dapr/dapr/tests/integration/framework"
	procinjector "github.com/dapr/dapr/tests/integration/framework/process/injector"
	procsentry "github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(yamlBody))
}

// yamlBody verifies that an admission review written in YAML is not decoded,
// even when sent with the JSON content type, and that the same review in JSON
// is still injected.
type yamlBody struct {
	injector *procinjector.Injector
}

func (y *yamlBody) Setup(t *testing.T) []framework.Option {
	sentry := procsentry.New(t,
		procsentry.WithTrustDomain("integration.test.dapr.io"),
		procsentry.WithNamespace("dapr-system"),
	)
	y.injector = procinjector.New(t,
		procinjector.WithNamespace("dapr-system"),
		procinjector.WithSentry(sentry),
	)
	return []framework.Option{
		framework.WithProcesses(sentry, y.injector),
	}
}

func (y *yamlBody) Run(t *testing.T, ctx context.Context) {
	y.injector.WaitUntilRunning(t, ctx)

	const yamlReview = `apiVersion: admission.k8s.io/v1
kind: AdmissionReview
request:
  uid: 00000000-0000-0000-0000-000000000001
  kind: {group: "", version: v1, kind: Pod}
  name: yaml-app
  namespace: dapr-system
  operation: CREATE
  userInfo: {groups: ["system:masters"]}
  object:
    apiVersion: v1
    kind: Pod
    metadata:
      name: yaml-app
      namespace: default
      annotations: {dapr.io/enabled: "true", dapr.io/app-id: yaml-app}
    spec:
      containers:
      - {name: main, image: "docker.io/app:latest"}
`

	httpClient := &http.Client{
		Transport: &http.Transport{
			//nolint:gosec
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	t.Cleanup(httpClient.CloseIdleConnections)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("https://localhost:%d/mutate", y.injector.Port()), strings.NewReader(yamlReview))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	require.NoError(t, err)
	var ar admissionv1.AdmissionReview
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&ar))
	require.NoError(t, resp.Body.Close())

	require.NotNil(t, ar.Response)
	assert.False(t, ar.Response.Allowed, "a YAML review must not be decoded")
	assert.Empty(t, ar.Response.Patch)
	assert.Empty(t, ar.Response.UID, "the request must not have been parsed")
	require.NotNil(t, ar.Response.Result)
	assert.NotEmpty(t, ar.Response.Result.Message)

	ar = y.injector.SendAdmission(t, ctx, admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{Kind: "AdmissionReview", APIVersion: "admission.k8s.io/v1"},
		Request: &admissionv1.AdmissionRequest{
			UID:       uuid.NewUUID(),
			Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
			Name:      "yaml-app",
			Namespace: "dapr-system",
			Operation: "CREATE",
			UserInfo:  authenticationv1.UserInfo{Groups: []string{"system:masters"}},
			Object: runtime.RawExtension{Raw: buildPod("yaml-app", map[string]string{
				"dapr.io/enabled": "true",
				"dapr.io/app-id":  "yaml-app",
			})},
		},
	})
	require.NotNil(t, ar.Response)
	assert.True(t, ar.Response.Allowed)
	assert.Contains(t, string(ar.Response.Patch), `"daprd"`)
}
