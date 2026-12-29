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

package http

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(basic))
}

type basic struct {
	daprd *daprd.Daprd
}

const componentYAML = `
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mystore
spec:
  type: binarystore.in-memory
  version: v1
  metadata:
    - name: maxSize
      value: "6291456"
    - name: maxTotalSize
      value: "8388608"
`

func (b *basic) Setup(t *testing.T) []framework.Option {
	// The body limit subtests expect a 4 MiB limit.
	b.daprd = daprd.New(t, daprd.WithResourceFiles(componentYAML), daprd.WithMaxBodySize("4Mi"))
	return []framework.Option{
		framework.WithProcesses(b.daprd),
	}
}

func (b *basic) Run(t *testing.T, ctx context.Context) {
	b.daprd.WaitUntilRunning(t, ctx)
	base := fmt.Sprintf("http://%s/v1.0-alpha1/binarystore/mystore", b.daprd.HTTPAddress())
	httpClient := client.HTTP(t)

	t.Run("PUT then GET round-trips bytes", func(t *testing.T) {
		payload := []byte("the quick brown fox")

		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/fox.bin", strings.NewReader(string(payload)))
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusNoContent, resp.StatusCode)

		req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/fox.bin", nil)
		require.NoError(t, err)
		resp, err = httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/octet-stream", resp.Header.Get("content-type"))
		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, payload, got)
	})

	t.Run("file name escaping", func(t *testing.T) {
		tests := []struct {
			name    string
			path    string
			payload string
		}{
			{name: "plus", path: "file+name.bin", payload: "plus"},
			{name: "encoded space", path: "file%20name.bin", payload: "space"},
			{name: "nested path", path: "a%2Fb.bin", payload: "nested"},
		}

		for _, test := range tests {
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/"+test.path, strings.NewReader(test.payload))
			require.NoError(t, err)
			resp, err := httpClient.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+test.path, nil)
				require.NoError(t, err)
				resp, err := httpClient.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, http.StatusOK, resp.StatusCode)

				got, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				assert.Equal(t, test.payload, string(got))
			})
		}
	})

	t.Run("PUT validates file name", func(t *testing.T) {
		tests := []struct {
			name        string
			fileName    string
			requestPath string
			statusCode  int
		}{
			{name: "valid", fileName: "valid-name.bin", statusCode: http.StatusNoContent},
			{name: "parent path", fileName: "../x.bin", statusCode: http.StatusBadRequest},
			{name: "leading slash", fileName: "/x.bin", statusCode: http.StatusBadRequest},
			{name: "backslash", fileName: `a\b.bin`, statusCode: http.StatusBadRequest},
			{name: "asterisk", requestPath: "a*.bin", statusCode: http.StatusBadRequest},
			{name: "dot", requestPath: "%2E", statusCode: http.StatusBadRequest},
			{name: "parent directory", requestPath: "%2E%2E", statusCode: http.StatusBadRequest},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				requestPath := test.requestPath
				if requestPath == "" {
					requestPath = url.PathEscape(test.fileName)
				}

				req, err := http.NewRequestWithContext(
					ctx,
					http.MethodPut,
					base+"/"+requestPath,
					strings.NewReader("payload"),
				)
				require.NoError(t, err)
				resp, err := httpClient.Do(req)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				assert.Equal(t, test.statusCode, resp.StatusCode)
			})
		}
	})

	// Runs before "upload larger than 4 MiB body limit succeeds" so the
	// store still has enough total headroom to surface ErrFileTooLarge
	// (per-file limit) rather than ErrStoreFull.
	t.Run("upload exceeding component maxSize returns 413", func(t *testing.T) {
		payload := bytes.Repeat([]byte{0xAB}, 7<<20)

		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/too-large.bin", bytes.NewReader(payload))
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
	})

	t.Run("upload larger than 4 MiB body limit succeeds", func(t *testing.T) {
		payload := bytes.Repeat([]byte{0xAB}, 5<<20)

		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/large.bin", bytes.NewReader(payload))
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusNoContent, resp.StatusCode)

		req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/large.bin", nil)
		require.NoError(t, err)
		resp, err = httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, payload, got)
	})

	// The store holds ~5 MiB at this point, so a 4 MiB upload (under the
	// per-file limit) overflows the 8 MiB maxTotalSize and fills the store.
	t.Run("upload filling the store returns 507", func(t *testing.T) {
		payload := bytes.Repeat([]byte{0xCD}, 4<<20)

		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/fills-store.bin", bytes.NewReader(payload))
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusInsufficientStorage, resp.StatusCode)
	})

	t.Run("POST without overwrite conflicts on existing file", func(t *testing.T) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/conflict.bin", strings.NewReader("first"))
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusNoContent, resp.StatusCode)

		req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"/conflict.bin", strings.NewReader("second"))
		require.NoError(t, err)
		resp, err = httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusConflict, resp.StatusCode)
	})

	t.Run("GET missing file returns 404", func(t *testing.T) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/missing.bin", nil)
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("DELETE removes file then GET 404", func(t *testing.T) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/del.bin", strings.NewReader("bye"))
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())

		req, err = http.NewRequestWithContext(ctx, http.MethodDelete, base+"/del.bin", nil)
		require.NoError(t, err)
		resp, err = httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusNoContent, resp.StatusCode)

		req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/del.bin", nil)
		require.NoError(t, err)
		resp, err = httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("component not found returns 400", func(t *testing.T) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://%s/v1.0-alpha1/binarystore/nope/x.bin", b.daprd.HTTPAddress()), nil)
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})
}
