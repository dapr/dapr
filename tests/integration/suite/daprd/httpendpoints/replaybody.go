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

package httpendpoints

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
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
	suite.Register(new(replaybody))
}

const (
	replayBodyFirst  = "first part of the body of a"
	replayBodySecond = "second part of the body of a"
)

// replaybody checks that net/http's client, which can still be reading the
// body of request a after daprd has finished a, cannot write that body into
// the replay buffer of request b. The retry policy makes daprd keep every
// request body for a replay. The endpoint is plain HTTP: net/http's HTTP/1
// client lets daprd read the end of a response 50ms after it, even while it
// is still writing the request body. Its HTTP/2 client waits for the request
// body instead. daprd runs with GOMAXPROCS=1, so the replay buffer a returns
// to the pool is the one b takes from it.
type replaybody struct {
	daprd   *daprd.Daprd
	logline *logline.LogLine

	bStarted chan struct{}
	bRelease chan struct{}

	lock    sync.Mutex
	aBodies []string
	bBodies []string
}

func (r *replaybody) Setup(t *testing.T) []framework.Option {
	r.bStarted = make(chan struct{})
	r.bRelease = make(chan struct{})

	srv := prochttp.New(t,
		// Fails a, with a code the retry policy does not retry, as soon as
		// it has the first part of the body. Full duplex lets the server
		// answer before it has read the rest of the body.
		prochttp.WithHandlerFunc("/a", func(w http.ResponseWriter, req *http.Request) {
			if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			body := make([]byte, len(replayBodyFirst))
			_, err := io.ReadFull(req.Body, body)
			if err != nil {
				body = []byte("error: " + err.Error())
			}
			r.lock.Lock()
			r.aBodies = append(r.aBodies, string(body))
			r.lock.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
		}),
		// Records the body of every attempt of b, and fails the first
		// attempt once the test lets it.
		prochttp.WithHandlerFunc("/b", func(w http.ResponseWriter, req *http.Request) {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				body = []byte("error: " + err.Error())
			}
			r.lock.Lock()
			r.bBodies = append(r.bBodies, string(body))
			first := len(r.bBodies) == 1
			r.lock.Unlock()
			if first {
				close(r.bStarted)
				select {
				case <-r.bRelease:
				case <-req.Context().Done():
				}
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Write([]byte("b-ok"))
		}),
	)

	// daprd logs this when it has given up on a, right before it closes a
	// and returns its replay buffer to the pool.
	r.logline = logline.New(t, logline.WithStdoutLineContains(
		"HTTP service invocation failed to complete with error",
	))

	r.daprd = daprd.New(t,
		daprd.WithExecOptions(exec.WithEnvVars(t, "GOMAXPROCS", "1")),
		daprd.WithLogLineStdout(r.logline),
		daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: HTTPEndpoint
metadata:
  name: foo
spec:
  version: v1alpha1
  baseURL: "http://localhost:%d"
`, srv.Port()), `
apiVersion: dapr.io/v1alpha1
kind: Resiliency
metadata:
  name: retry
spec:
  policies:
    retries:
      retry:
        policy: constant
        duration: 1ms
        maxRetries: 3
        matching:
          httpStatusCodes: "500"
  targets:
    apps:
      foo:
        retry: retry
`),
	)

	return []framework.Option{
		framework.WithProcesses(srv, r.logline, r.daprd),
	}
}

func (r *replaybody) Run(t *testing.T, ctx context.Context) {
	r.daprd.WaitUntilRunning(t, ctx)

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Len(c, r.daprd.GetMetaHTTPEndpoints(t, ctx), 1)
	}, time.Second*5, time.Millisecond*10)

	httpClient := client.HTTP(t)
	url := fmt.Sprintf("http://%s/v1.0/invoke/foo/method/", r.daprd.HTTPAddress())

	type result struct {
		status int
		body   string
		err    error
	}
	do := func(req *http.Request, res chan<- result) {
		resp, err := httpClient.Do(req)
		if err != nil {
			res <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		res <- result{status: resp.StatusCode, body: string(body), err: err}
	}

	// Request a sends only the first part of its body. With "Connection:
	// close", daprd's HTTP server does not wait for the rest of the body
	// before it answers.
	bodyR, bodyW := io.Pipe()
	t.Cleanup(func() { bodyW.Close() })
	reqA, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"a", bodyR)
	require.NoError(t, err)
	reqA.ContentLength = int64(len(replayBodyFirst) + len(replayBodySecond))
	reqA.Close = true
	resA := make(chan result, 1)
	go do(reqA, resA)
	_, err = bodyW.Write([]byte(replayBodyFirst))
	require.NoError(t, err)

	// daprd has finished a, while its HTTP client is still blocked reading
	// the second part of the body of a.
	r.logline.EventuallyFoundAll(t)

	// Request b has no body, takes the replay buffer of a, and is retried.
	reqB, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"b", nil)
	require.NoError(t, err)
	resB := make(chan result, 1)
	go do(reqB, resB)
	select {
	case <-r.bStarted:
	case <-ctx.Done():
		require.Fail(t, "the first attempt of b did not reach the endpoint")
	}

	// The second part of the body of a reaches daprd's HTTP client now. The
	// response to a arrives once daprd has read it.
	_, err = bodyW.Write([]byte(replayBodySecond))
	require.NoError(t, err)
	require.NoError(t, bodyW.Close())
	select {
	case res := <-resA:
		require.NoError(t, res.err)
		assert.Equal(t, http.StatusServiceUnavailable, res.status)
	case <-ctx.Done():
		require.Fail(t, "a did not finish")
	}

	close(r.bRelease)
	select {
	case res := <-resB:
		require.NoError(t, res.err)
		assert.Equal(t, http.StatusOK, res.status)
		assert.Equal(t, "b-ok", res.body)
	case <-ctx.Done():
		require.Fail(t, "b did not finish")
	}

	r.lock.Lock()
	defer r.lock.Unlock()
	assert.Equal(t, []string{replayBodyFirst}, r.aBodies)
	assert.Equal(t, []string{"", ""}, r.bBodies,
		"each attempt of b must reach the endpoint with the empty body of b, never with the body of a")
}
