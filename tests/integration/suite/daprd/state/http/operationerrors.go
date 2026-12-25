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
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	nethttp "net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/statestore"
	"github.com/dapr/dapr/tests/integration/framework/process/statestore/inmemory"
	"github.com/dapr/dapr/tests/integration/framework/socket"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(operationerrors))
}

// operationerrors ensures that failed state store operations return rich errors
// while keeping their existing HTTP and error codes.
type operationerrors struct {
	daprd *daprd.Daprd
}

func (o *operationerrors) Setup(t *testing.T) []framework.Option {
	socket := socket.New(t)

	// Returns errors which are not Dapr errors for the operations which can't be
	// made to fail using the in-memory state store.
	failing := statestore.New(t,
		statestore.WithSocket(socket),
		statestore.WithStateStore(inmemory.New(t)),
		statestore.WithGetError(stderrors.New("get failure")),
		statestore.WithBulkGetError(stderrors.New("bulk get failure")),
	)

	o.daprd = daprd.New(t,
		daprd.WithSocket(t, socket),
		daprd.WithErrorCodeMetrics(t),
		daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mystore
spec:
  type: state.in-memory
  version: v1
---
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: failing
spec:
  type: state.%s
  version: v1
`, failing.SocketName())),
	)

	return []framework.Option{
		framework.WithProcesses(failing, o.daprd),
	}
}

func (o *operationerrors) Run(t *testing.T, ctx context.Context) {
	o.daprd.WaitUntilRunning(t, ctx)

	httpClient := client.HTTP(t)

	do := func(t *testing.T, method, path, body, etag string) *nethttp.Response {
		t.Helper()
		url := fmt.Sprintf("http://%s/v1.0/state/%s", o.daprd.HTTPAddress(), path)
		req, err := nethttp.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
		require.NoError(t, err)
		if etag != "" {
			req.Header.Set("If-Match", etag)
		}
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, resp.Body.Close()) })
		return resp
	}

	resp := do(t, nethttp.MethodPost, "mystore", `[{"key":"key1","value":"value1"}]`, "")
	require.Equal(t, nethttp.StatusNoContent, resp.StatusCode)

	tests := map[string]struct {
		method    string
		path      string
		body      string
		etag      string
		store     string
		status    int
		errorCode string
		message   string
	}{
		"get": {
			method:    nethttp.MethodGet,
			path:      "failing/key1",
			store:     "failing",
			status:    nethttp.StatusInternalServerError,
			errorCode: "ERR_STATE_GET",
			message:   "fail to get key1 from state store failing: ",
		},
		"bulk get": {
			method:    nethttp.MethodPost,
			path:      "failing/bulk",
			body:      `{"keys":["key1","key2"]}`,
			store:     "failing",
			status:    nethttp.StatusInternalServerError,
			errorCode: "ERR_STATE_BULK_GET",
			message:   "bulk get failure",
		},
		"save": {
			method:    nethttp.MethodPost,
			path:      "mystore",
			body:      `[{"key":"key1","value":"value","etag":"12345"}]`,
			store:     "mystore",
			status:    nethttp.StatusConflict,
			errorCode: "ERR_STATE_SAVE",
			message:   "failed saving state in state store mystore: ",
		},
		"delete": {
			method:    nethttp.MethodDelete,
			path:      "mystore/key1",
			etag:      "12345",
			store:     "mystore",
			status:    nethttp.StatusConflict,
			errorCode: "ERR_STATE_DELETE",
			message:   "failed deleting state with key key1: ",
		},
		"transaction": {
			method:    nethttp.MethodPost,
			path:      "mystore/transaction",
			body:      `{"operations":[{"operation":"upsert","request":{"key":"key1","value":"value","etag":"12345"}}]}`,
			store:     "mystore",
			status:    nethttp.StatusInternalServerError,
			errorCode: "ERR_STATE_TRANSACTION",
			message:   "error while executing state transaction: ",
		},
		"transaction operation not supported": {
			method:    nethttp.MethodPost,
			path:      "mystore/transaction",
			body:      `{"operations":[{"operation":"unknown","request":{"key":"key1"}}]}`,
			store:     "mystore",
			status:    nethttp.StatusBadRequest,
			errorCode: "ERR_NOT_SUPPORTED_STATE_OPERATION",
			message:   "operation type unknown not supported",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			resp := do(t, test.method, test.path, test.body, test.etag)
			assert.Equal(t, test.status, resp.StatusCode)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

			var data struct {
				ErrorCode string           `json:"errorCode"`
				Message   string           `json:"message"`
				Details   []map[string]any `json:"details"`
			}
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&data))
			assert.Equal(t, test.errorCode, data.ErrorCode)
			assert.Contains(t, data.Message, test.message)

			require.Len(t, data.Details, 2)
			var errInfo, resInfo map[string]any
			for _, d := range data.Details {
				switch d["@type"] {
				case ErrInfoType:
					errInfo = d
				case ResourceInfoType:
					resInfo = d
				default:
					require.FailNow(t, "unexpected status detail")
				}
			}

			require.NotEmpty(t, errInfo, "ErrorInfo should be present")
			assert.Equal(t, "dapr.io", errInfo["domain"])
			assert.Equal(t, test.errorCode, errInfo["reason"])

			require.NotEmpty(t, resInfo, "ResourceInfo should be present")
			assert.Equal(t, "state", resInfo["resource_type"])
			assert.Equal(t, test.store, resInfo["resource_name"])

			assert.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.True(c, o.daprd.Metrics(c, ctx).MatchMetricAndSum(c, 1, "dapr_error_code_total", "category:state", "error_code:"+test.errorCode))
			}, time.Second*10, time.Millisecond*10)
		})
	}
}
