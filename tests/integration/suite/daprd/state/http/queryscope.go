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
	"encoding/json"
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
	suite.Register(new(queryscope))
}

// queryscope ensures the state query API returns only the rows of the calling
// app when the store holds the rows of several apps.
type queryscope struct {
	daprd *daprd.Daprd
}

func (q *queryscope) Setup(t *testing.T) []framework.Option {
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
`, store.SocketName())),
	)

	return []framework.Option{
		framework.WithProcesses(store, q.daprd),
	}
}

func (q *queryscope) Run(t *testing.T, ctx context.Context) {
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

	var got struct {
		Results []struct {
			Key string `json:"key"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal(body, &got))
	require.Len(t, got.Results, 1, string(body))
	assert.Equal(t, "summary", got.Results[0].Key)
	assert.NotContains(t, string(body), "4111")
}
