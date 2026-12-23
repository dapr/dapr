/*
Copyright 2024 The Dapr Authors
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

package pathmatching

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(autoRegistration))
}

type autoRegistration struct {
	daprd *daprd.Daprd
}

func (h *autoRegistration) Setup(t *testing.T) []framework.Option {
	app := app.New(t,
		app.WithHandlerFunc("/orders/{orderID}", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, "OK")
		}),
		app.WithHandlerFunc("/orders/{orderID}/", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, "OK")
		}),
	)

	h.daprd = daprd.New(t,
		daprd.WithAppPort(app.Port()),
		daprd.WithAppProtocol("http"),
		daprd.WithAppID("myapp"),
		daprd.WithInMemoryStateStore("mystore"),
		daprd.WithConfigManifests(t, `
apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pathMatchingAuto
spec:
  metrics:
    http:
      increasedCardinality: false
      pathMatching:
        - /orders/{orderID}
`),
	)

	return []framework.Option{
		framework.WithProcesses(app, h.daprd),
	}
}

func (h *autoRegistration) Run(t *testing.T, ctx context.Context) {
	h.daprd.WaitUntilRunning(t, ctx)

	t.Run("auto-registration matches service invocation", func(t *testing.T) {
		h.daprd.HTTPGet2xx(t, ctx, "/v1.0/invoke/myapp/method/orders/1234")
		h.daprd.HTTPGet2xx(t, ctx, "/v1.0/invoke/myapp/method/orders/5678")

		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			metrics := h.daprd.Metrics(c, ctx).All()

			count := int(metrics["dapr_http_server_request_count|app_id:myapp|method:GET|path:/v1.0/invoke/{app_id}/method/orders/{orderID}|status:200"])
			assert.Equal(c, 2, count, "Expected 2 aggregated requests")
		}, time.Second*10, time.Millisecond*10)
	})

	t.Run("a trailing slash matches the rule without it", func(t *testing.T) {
		h.daprd.HTTPGet2xx(t, ctx, "/v1.0/invoke/myapp/method/orders/9999/")

		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			metrics := h.daprd.Metrics(c, ctx).All()
			assert.Equal(c, 3, int(metrics["dapr_http_server_request_count|app_id:myapp|method:GET|path:/v1.0/invoke/{app_id}/method/orders/{orderID}|status:200"]))
			assert.Equal(c, 3, int(metrics["dapr_http_client_completed_count|app_id:myapp|method:GET|path:/orders/{orderID}|status:200"]))
		}, time.Second*10, time.Millisecond*10)
	})
}
