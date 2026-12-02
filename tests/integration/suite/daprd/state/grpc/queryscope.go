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

package grpc

import (
	"context"
	"fmt"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	compv1pb "github.com/dapr/dapr/pkg/proto/components/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/statestore"
	"github.com/dapr/dapr/tests/integration/framework/process/statestore/inmemory"
	"github.com/dapr/dapr/tests/integration/framework/socket"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(queryscope))
}

// queryscope ensures the gRPC state query API returns only the rows of the
// calling app, and passes on the token of the next page.
type queryscope struct {
	daprd *daprd.Daprd
}

func (q *queryscope) Setup(t *testing.T) []framework.Option {
	if runtime.GOOS == "windows" {
		t.Skip("skipping unix socket based test on windows")
	}

	socket := socket.New(t)

	store := statestore.New(t,
		statestore.WithSocket(socket),
		statestore.WithStateStore(inmemory.New(t)),
		statestore.WithQueryResponse(&compv1pb.QueryResponse{
			Items: []*compv1pb.QueryItem{
				{Key: "payments||card", Data: []byte(`"4111-1111-1111-1111"`)},
				{Key: "reports||summary", Data: []byte(`"ok"`)},
			},
			Token: "next-page",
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

	resp, err := q.daprd.GRPCClient(t, ctx).QueryStateAlpha1(ctx, &rtv1.QueryStateRequest{
		StoreName: "mystore",
		Query:     `{"filter":{}}`,
	})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), 1)
	assert.Equal(t, "summary", resp.GetResults()[0].GetKey())
	assert.Equal(t, "next-page", resp.GetToken())
}
