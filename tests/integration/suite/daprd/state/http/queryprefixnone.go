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

package http

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	compv1pb "github.com/dapr/dapr/pkg/proto/components/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/statestore"
	"github.com/dapr/dapr/tests/integration/framework/process/statestore/inmemory"
	"github.com/dapr/dapr/tests/integration/framework/socket"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(queryprefixnone))
}

// queryprefixnone ensures the state query API still returns every row of a
// store whose keyPrefix is none, which apps share by design.
type queryprefixnone struct {
	daprd *daprd.Daprd
}

func (q *queryprefixnone) Setup(t *testing.T) []framework.Option {
	if runtime.GOOS == "windows" {
		t.Skip("skipping unix socket based test on windows")
	}

	socket := socket.New(t)

	// The store answers every query with the rows of two apps, as a store
	// shared by both does for an empty filter.
	store := statestore.New(t,
		statestore.WithSocket(socket),
		statestore.WithStateStore(inmemory.New(t)),
		statestore.WithQueryResponse(&compv1pb.QueryResponse{
			Items: []*compv1pb.QueryItem{
				{Key: "payments||card", Data: []byte(`"4111-1111-1111-1111"`)},
				{Key: "reports||summary", Data: []byte(`"ok"`)},
				{Key: "reports2||other", Data: []byte(`"other"`)},
			},
		}),
	)

	q.daprd = daprd.New(t,
		daprd.WithAppID("reports"),
		daprd.WithSocket(t, socket),
		daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mystore
spec:
  type: state.%s
  version: v1
  metadata:
  - name: keyPrefix
    value: none
`, store.SocketName())),
	)

	return []framework.Option{
		framework.WithProcesses(store, q.daprd),
	}
}

func (q *queryprefixnone) Run(t *testing.T, ctx context.Context) {
	q.daprd.WaitUntilRunning(t, ctx)

	url := fmt.Sprintf("http://%s/v1.0-alpha1/state/mystore/query", q.daprd.HTTPAddress())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(`{"filter":{}}`))
	require.NoError(t, err)
	resp, err := client.HTTP(t).Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	for _, key := range []string{`"key":"card"`, `"key":"summary"`, `"key":"other"`} {
		assert.Contains(t, string(body), key)
	}
}
