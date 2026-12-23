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

package operator

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/kubernetes"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	procoperator "github.com/dapr/dapr/tests/integration/framework/process/operator"
	procsentry "github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(convertbodylimit))
}

// convertbodylimit ensures the conversion webhook, which takes requests
// without client authentication, refuses a request body over its size limit.
type convertbodylimit struct {
	sentry   *procsentry.Sentry
	kubeapi  *kubernetes.Kubernetes
	operator *procoperator.Operator
	logline  *logline.LogLine
}

func (c *convertbodylimit) Setup(t *testing.T) []framework.Option {
	c.sentry = procsentry.New(t, procsentry.WithTrustDomain("integration.test.dapr.io"))

	c.kubeapi = kubernetes.New(t,
		kubernetes.WithBaseOperatorAPI(t,
			spiffeid.RequireTrustDomainFromString("integration.test.dapr.io"),
			"default",
			c.sentry.Port(),
		),
	)

	c.logline = logline.New(t,
		logline.WithStdoutLineContains("metrics server started on 127.0.0.1:"),
	)

	c.operator = procoperator.New(t,
		procoperator.WithNamespace("default"),
		procoperator.WithKubeconfigPath(c.kubeapi.KubeconfigPath(t)),
		procoperator.WithTrustAnchorsFile(c.sentry.TrustAnchorsFile(t)),
		procoperator.WithExecOptions(exec.WithStdout(c.logline.Stdout())),
	)

	return []framework.Option{
		framework.WithProcesses(c.logline, c.kubeapi, c.sentry, c.operator),
	}
}

func (c *convertbodylimit) Run(t *testing.T, ctx context.Context) {
	c.sentry.WaitUntilRunning(t, ctx)
	c.operator.WaitUntilRunning(t, ctx)
	c.logline.EventuallyFoundAll(t)

	client := &http.Client{Transport: &http.Transport{
		//nolint:gosec
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}}
	t.Cleanup(client.CloseIdleConnections)

	convert := func(pad int) (int, string) {
		review := fmt.Sprintf(`{"apiVersion":"apiextensions.k8s.io/v1","kind":"ConversionReview","request":{"uid":"1","desiredAPIVersion":"dapr.io/v2alpha1","objects":[{"apiVersion":"dapr.io/v1alpha1","kind":"Subscription","metadata":{"name":"sub","namespace":"default","annotations":{"pad":"%s"}},"spec":{"pubsubname":"pubsub","topic":"orders","route":"/orders"}}]}}`,
			strings.Repeat("a", pad))
		url := fmt.Sprintf("https://localhost:%d/convert", c.operator.WebhookPort())
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(review))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp.StatusCode, string(body)
	}

	code, body := convert(1)
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, `"status":"Success"`)

	code, _ = convert(8 << 20)
	assert.Equal(t, http.StatusBadRequest, code)
}
