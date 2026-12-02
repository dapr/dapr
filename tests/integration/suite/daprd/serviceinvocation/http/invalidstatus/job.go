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

package invalidstatus

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(job))
}

// job ensures an app answering a job trigger with a status code that cannot
// be written to a response does not stop daprd: the trigger fails and is
// retried.
type job struct {
	daprd     *daprd.Daprd
	scheduler *scheduler.Scheduler
	lis       net.Listener
	triggered chan struct{}
}

func (j *job) Setup(t *testing.T) []framework.Option {
	var err error
	j.lis, err = net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	t.Cleanup(func() { j.lis.Close() })

	// net/http refuses to write this status, so the app speaks HTTP by hand.
	j.triggered = make(chan struct{}, 10)
	go func() {
		for {
			conn, aerr := j.lis.Accept()
			if aerr != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, rerr := bufio.NewReader(conn).ReadString('\n')
				if rerr != nil {
					return
				}
				status := "404 Not Found"
				if strings.Contains(line, " /job/") {
					status = "099 Out Of Range"
					j.triggered <- struct{}{}
				}
				_, _ = conn.Write([]byte("HTTP/1.1 " + status + "\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
			}()
		}
	}()

	j.scheduler = scheduler.New(t)
	j.daprd = daprd.New(t,
		daprd.WithSchedulerAddresses(j.scheduler.Address()),
		daprd.WithAppPort(j.lis.Addr().(*net.TCPAddr).Port),
	)

	return []framework.Option{
		framework.WithProcesses(j.scheduler, j.daprd),
	}
}

func (j *job) Run(t *testing.T, ctx context.Context) {
	j.scheduler.WaitUntilRunning(t, ctx)
	j.daprd.WaitUntilRunning(t, ctx)

	url := fmt.Sprintf("http://%s/v1.0-alpha1/jobs/orders", j.daprd.HTTPAddress())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(`{"dueTime":"0s","data":"test"}`))
	require.NoError(t, err)
	resp, err := client.HTTP(t).Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	// The second trigger is the retry of the first, which a daprd stopped by
	// the first response would never send.
	for range 2 {
		select {
		case <-j.triggered:
		case <-ctx.Done():
			require.Fail(t, "job was not triggered")
		}
	}

	j.daprd.HTTPGet2xx(t, ctx, "/v1.0/healthz")
}
