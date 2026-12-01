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
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(failedtx))
}

// failedtx runs a transaction that fails on an etag mismatch. The outbox has
// already published its internal message, whose state is never written. The
// outbox must give up on that message after its retry limit, so that the
// events of later transactions are still delivered.
type failedtx struct {
	daprd *daprd.Daprd
	msgCh chan map[string]any
}

func (o *failedtx) Setup(t *testing.T) []framework.Option {
	o.msgCh = make(chan map[string]any, 10)

	app := app.New(t,
		app.WithHandlerFunc("/test", func(w http.ResponseWriter, r *http.Request) {
			var ce map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&ce))
			o.msgCh <- ce
		}),
	)

	o.daprd = daprd.New(t,
		daprd.WithAppID("outboxtest"),
		daprd.WithAppPort(app.Port()),
		daprd.WithResourceFiles(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mystore
spec:
  type: state.in-memory
  version: v1
  metadata:
  - name: outboxPublishPubsub
    value: "mypubsub"
  - name: outboxPublishTopic
    value: "test"
  - name: outboxDiscardWhenMissingState
    value: "true"
`,
			`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: 'mypubsub'
spec:
  type: pubsub.in-memory
  version: v1
`,
			`
apiVersion: dapr.io/v2alpha1
kind: Subscription
metadata:
  name: 'order'
spec:
  topic: 'test'
  routes:
    default: '/test'
  pubsubname: 'mypubsub'
scopes:
- outboxtest
`))

	return []framework.Option{
		framework.WithProcesses(app, o.daprd),
	}
}

func (o *failedtx) Run(t *testing.T, ctx context.Context) {
	o.daprd.WaitUntilRunning(t, ctx)

	httpClient := client.HTTP(t)
	transaction := func(body string) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			fmt.Sprintf("http://%s/v1.0/state/mystore/transaction", o.daprd.HTTPAddress()), strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		return resp.StatusCode
	}
	receive := func(data string) {
		t.Helper()
		select {
		case ce := <-o.msgCh:
			assert.Equal(t, data, ce["data"])
		case <-time.After(30 * time.Second):
			require.Fail(t, "timed out waiting for the outbox message", data)
		}
	}

	require.Equal(t, http.StatusNoContent, transaction(`{"operations":[{"operation":"upsert","request":{"key":"1","value":"created"}}]}`))
	receive("created")

	// The etag does not match, so the transaction fails after the outbox has
	// published its internal message.
	require.Equal(t, http.StatusInternalServerError,
		transaction(`{"operations":[{"operation":"upsert","request":{"key":"1","value":"rejected","etag":"9","options":{"concurrency":"first-write"}}}]}`))

	// The in-memory pub/sub hands the internal messages of a topic to the
	// outbox one at a time, so this transaction waits until the outbox has
	// given up on the failed one.
	require.Equal(t, http.StatusNoContent, transaction(`{"operations":[{"operation":"upsert","request":{"key":"2","value":"after"}}]}`))
	receive("after")
	assert.Never(t, func() bool { return len(o.msgCh) > 0 }, 3*time.Second, 100*time.Millisecond,
		"the event of the failed transaction was delivered")
}
