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

package apps

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(circuitbreakerconcurrent))
}

// circuitbreakerconcurrent invokes, at the same time, an app with its own
// circuit breaker and apps which fall back to the default one, whose circuit
// breaker caches are created on their first call. Every call must succeed and
// the sidecar must keep serving. The lookups and the inserts used to race on
// the same map; a race is not deterministic, so this only guards the code
// path against regressions.
type circuitbreakerconcurrent struct {
	client  *daprd.Daprd
	servers [3]*daprd.Daprd
	calls   atomic.Int32
}

func (c *circuitbreakerconcurrent) Setup(t *testing.T) []framework.Option {
	srv := app.New(t,
		app.WithHandlerFunc("/hello", func(http.ResponseWriter, *http.Request) {
			c.calls.Add(1)
		}),
	)

	procs := make([]process.Interface, 0, 1+len(c.servers))
	procs = append(procs, srv)
	for i := range c.servers {
		c.servers[i] = daprd.New(t,
			daprd.WithAppID(fmt.Sprintf("server%d", i)),
			daprd.WithAppPort(srv.Port()),
		)
		procs = append(procs, c.servers[i])
	}

	c.client = daprd.New(t,
		daprd.WithResourceFiles(`
apiVersion: dapr.io/v1alpha1
kind: Resiliency
metadata:
  name: myresiliency
spec:
  policies:
    circuitBreakers:
      DefaultAppCircuitBreakerPolicy:
        maxRequests: 1
        timeout: 5s
        trip: consecutiveFailures >= 3
      server0CB:
        maxRequests: 1
        timeout: 5s
        trip: consecutiveFailures >= 3
  targets:
    apps:
      server0:
        circuitBreaker: server0CB
`),
	)

	return []framework.Option{
		framework.WithProcesses(append(procs, c.client)...),
	}
}

func (c *circuitbreakerconcurrent) Run(t *testing.T, ctx context.Context) {
	c.client.WaitUntilRunning(t, ctx)
	for _, server := range c.servers {
		server.WaitUntilAppHealth(t, ctx)
	}

	const (
		workers        = 8
		callsPerWorker = 5
	)

	httpClient := client.HTTP(t)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, server := range c.servers {
		for range workers {
			wg.Go(func() {
				<-start
				// Distinct methods are distinct circuit breakers of the app.
				for i := range callsPerWorker {
					url := fmt.Sprintf("http://%s/v1.0/invoke/%s/method/hello?call=%d", c.client.HTTPAddress(), server.AppID(), i)
					req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
					if !assert.NoError(t, err) { //nolint:testifylint
						return
					}
					resp, err := httpClient.Do(req)
					if !assert.NoError(t, err) {
						return
					}
					assert.NoError(t, resp.Body.Close())
					assert.Equal(t, http.StatusOK, resp.StatusCode)
				}
			})
		}
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int32(len(c.servers)*workers*callsPerWorker), c.calls.Load())

	// The sidecar is still up and the circuit breakers stayed closed.
	c.client.HTTPGet2xx(t, ctx, "/v1.0/invoke/server0/method/hello")
	c.client.HTTPGet2xx(t, ctx, "/v1.0/invoke/server1/method/hello")
}
