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

package logs

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(timeoutcancelled))
}

// timeoutcancelled checks that no timeout is logged when the client drops the
// request before the timeout policy fires.
type timeoutcancelled struct {
	caller  *daprd.Daprd
	target  *daprd.Daprd
	logline *logline.LogLine

	started   chan struct{}
	cancelled chan struct{}
}

func (o *timeoutcancelled) Setup(t *testing.T) []framework.Option {
	o.started = make(chan struct{}, 1)
	o.cancelled = make(chan struct{}, 1)

	handler := http.NewServeMux()
	handler.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		o.started <- struct{}{}
		<-r.Context().Done()
		o.cancelled <- struct{}{}
	})
	app := prochttp.New(t, prochttp.WithHandler(handler))

	o.target = daprd.New(t, daprd.WithAppPort(app.Port()))

	o.logline = logline.New(t, logline.WithCaptureAll())
	o.caller = daprd.New(t,
		daprd.WithResourceFiles(`
apiVersion: dapr.io/v1alpha1
kind: Resiliency
metadata:
  name: myresiliency
spec:
  policies:
    timeouts:
      downstream: 30s
  targets:
    apps:
      `+o.target.AppID()+`:
        timeout: downstream
`),
		daprd.WithExecOptions(
			exec.WithStdout(o.logline.Stdout()),
			exec.WithStderr(o.logline.Stderr()),
		),
	)

	return []framework.Option{
		framework.WithProcesses(app, o.logline, o.target, o.caller),
	}
}

func (o *timeoutcancelled) Run(t *testing.T, ctx context.Context) {
	o.caller.WaitUntilRunning(t, ctx)
	o.target.WaitUntilRunning(t, ctx)

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
		fmt.Sprintf("http://localhost:%d/v1.0/invoke/%s/method/slow", o.caller.HTTPPort(), o.target.AppID()), nil)
	require.NoError(t, err)

	errCh := make(chan error, 1)
	go func() {
		resp, rerr := client.HTTP(t).Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		errCh <- rerr
	}()

	select {
	case <-o.started:
	case <-time.After(time.Second * 10):
		require.Fail(t, "app was not called")
	}
	cancel()
	require.ErrorIs(t, <-errCh, context.Canceled)
	select {
	case <-o.cancelled:
	case <-time.After(time.Second * 10):
		require.Fail(t, "cancellation did not reach the app")
	}

	assert.Never(t, func() bool {
		return o.logline.Count("Resiliency timeout (") > 0
	}, time.Second, time.Millisecond*10)
}
