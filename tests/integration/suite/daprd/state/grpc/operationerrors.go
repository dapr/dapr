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

package grpc

import (
	"context"
	stderrors "errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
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
// while keeping their existing gRPC and error codes.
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

	client := o.daprd.GRPCClient(t, ctx)

	_, err := client.SaveState(ctx, &rtv1.SaveStateRequest{
		StoreName: "mystore",
		States: []*commonv1.StateItem{
			{Key: "key1", Value: []byte("value1")},
			{Key: "key2", Value: []byte("value2")},
		},
	})
	require.NoError(t, err)

	badEtag := &commonv1.Etag{Value: "12345"}

	tests := map[string]struct {
		call    func() error
		store   string
		code    codes.Code
		reason  string
		message string
	}{
		"get": {
			call: func() error {
				_, err := client.GetState(ctx, &rtv1.GetStateRequest{StoreName: "failing", Key: "key1"})
				return err
			},
			store:   "failing",
			code:    codes.Internal,
			reason:  "ERR_STATE_GET",
			message: "fail to get key1 from state store failing: ",
		},
		"bulk get": {
			call: func() error {
				_, err := client.GetBulkState(ctx, &rtv1.GetBulkStateRequest{StoreName: "failing", Keys: []string{"key1", "key2"}})
				return err
			},
			store:   "failing",
			code:    codes.Internal,
			reason:  "ERR_STATE_BULK_GET",
			message: "bulk get failure",
		},
		"save": {
			call: func() error {
				_, err := client.SaveState(ctx, &rtv1.SaveStateRequest{
					StoreName: "mystore",
					States:    []*commonv1.StateItem{{Key: "key1", Value: []byte("value"), Etag: badEtag}},
				})
				return err
			},
			store:   "mystore",
			code:    codes.Aborted,
			reason:  "ERR_STATE_SAVE",
			message: "failed saving state in state store mystore: ",
		},
		"delete": {
			call: func() error {
				_, err := client.DeleteState(ctx, &rtv1.DeleteStateRequest{StoreName: "mystore", Key: "key1", Etag: badEtag})
				return err
			},
			store:   "mystore",
			code:    codes.Aborted,
			reason:  "ERR_STATE_DELETE",
			message: "failed deleting state with key key1: ",
		},
		"bulk delete": {
			call: func() error {
				_, err := client.DeleteBulkState(ctx, &rtv1.DeleteBulkStateRequest{
					StoreName: "mystore",
					States:    []*commonv1.StateItem{{Key: "key1", Etag: badEtag}, {Key: "key2", Etag: badEtag}},
				})
				return err
			},
			store:   "mystore",
			code:    codes.Aborted,
			reason:  "ERR_STATE_BULK_DELETE",
			message: "failed deleting state in state store mystore: ",
		},
		"transaction": {
			call: func() error {
				_, err := client.ExecuteStateTransaction(ctx, &rtv1.ExecuteStateTransactionRequest{
					StoreName: "mystore",
					Operations: []*rtv1.TransactionalStateOperation{{
						OperationType: "upsert",
						Request:       &commonv1.StateItem{Key: "key1", Value: []byte("value"), Etag: badEtag},
					}},
				})
				return err
			},
			store:   "mystore",
			code:    codes.Internal,
			reason:  "ERR_STATE_TRANSACTION",
			message: "error while executing state transaction: ",
		},
		"transaction operation not supported": {
			call: func() error {
				_, err := client.ExecuteStateTransaction(ctx, &rtv1.ExecuteStateTransactionRequest{
					StoreName: "mystore",
					Operations: []*rtv1.TransactionalStateOperation{{
						OperationType: "unknown",
						Request:       &commonv1.StateItem{Key: "key1"},
					}},
				})
				return err
			},
			store:   "mystore",
			code:    codes.Unimplemented,
			reason:  "ERR_NOT_SUPPORTED_STATE_OPERATION",
			message: "operation type unknown not supported",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := test.call()
			require.Error(t, err)

			s, ok := status.FromError(err)
			require.True(t, ok)
			assert.Equal(t, test.code.String(), s.Code().String())
			assert.Contains(t, s.Message(), test.message)

			require.Len(t, s.Details(), 2)
			var errInfo *errdetails.ErrorInfo
			var resInfo *errdetails.ResourceInfo
			for _, detail := range s.Details() {
				switch d := detail.(type) {
				case *errdetails.ErrorInfo:
					errInfo = d
				case *errdetails.ResourceInfo:
					resInfo = d
				default:
					require.FailNow(t, "unexpected status detail")
				}
			}

			require.NotNil(t, errInfo, "ErrorInfo should be present")
			assert.Equal(t, test.reason, errInfo.GetReason())
			assert.Equal(t, "dapr.io", errInfo.GetDomain())

			require.NotNil(t, resInfo, "ResourceInfo should be present")
			assert.Equal(t, "state", resInfo.GetResourceType())
			assert.Equal(t, test.store, resInfo.GetResourceName())

			assert.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.True(c, o.daprd.Metrics(c, ctx).MatchMetricAndSum(c, 1, "dapr_error_code_total", "category:state", "error_code:"+test.reason))
			}, time.Second*10, time.Millisecond*10)
		})
	}

	t.Run("save invalid JSON", func(t *testing.T) {
		_, err := client.SaveState(ctx, &rtv1.SaveStateRequest{
			StoreName: "mystore",
			States: []*commonv1.StateItem{{
				Key:      "key1",
				Value:    []byte("{not-json"),
				Metadata: map[string]string{"contentType": "application/json"},
			}},
		})
		require.Error(t, err)

		s, ok := status.FromError(err)
		require.True(t, ok)
		assert.Equal(t, codes.InvalidArgument.String(), s.Code().String())
		assert.Contains(t, s.Message(), "failed saving state in state store mystore: ")
		assert.Len(t, s.Details(), 2)
	})
}
