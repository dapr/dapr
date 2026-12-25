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

package errors

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"

	kiterrors "github.com/dapr/kit/errors"
)

func TestStateStoreOperationErrors(t *testing.T) {
	tests := map[string]struct {
		err      error
		grpcCode codes.Code
		httpCode int
		code     string
		message  string
	}{
		"get": {
			err:      StateStore("mystore").GetFailed(codes.Internal, http.StatusInternalServerError, "key1", "boom"),
			grpcCode: codes.Internal,
			httpCode: http.StatusInternalServerError,
			code:     "ERR_STATE_GET",
			message:  "fail to get key1 from state store mystore: boom",
		},
		"bulk get": {
			err:      StateStore("mystore").BulkGetFailed(codes.DeadlineExceeded, http.StatusInternalServerError, "boom"),
			grpcCode: codes.DeadlineExceeded,
			httpCode: http.StatusInternalServerError,
			code:     "ERR_STATE_BULK_GET",
			message:  "boom",
		},
		"save": {
			err:      StateStore("mystore").SaveFailed(codes.Aborted, http.StatusConflict, "boom"),
			grpcCode: codes.Aborted,
			httpCode: http.StatusConflict,
			code:     "ERR_STATE_SAVE",
			message:  "failed saving state in state store mystore: boom",
		},
		"delete": {
			err:      StateStore("mystore").DeleteFailed(codes.InvalidArgument, http.StatusBadRequest, "key1", "boom"),
			grpcCode: codes.InvalidArgument,
			httpCode: http.StatusBadRequest,
			code:     "ERR_STATE_DELETE",
			message:  "failed deleting state with key key1: boom",
		},
		"bulk delete": {
			err:      StateStore("mystore").BulkDeleteFailed(codes.Internal, http.StatusInternalServerError, "boom"),
			grpcCode: codes.Internal,
			httpCode: http.StatusInternalServerError,
			code:     "ERR_STATE_BULK_DELETE",
			message:  "failed deleting state in state store mystore: boom",
		},
		"transaction": {
			err:      StateStore("mystore").TransactionFailed("boom"),
			grpcCode: codes.Internal,
			httpCode: http.StatusInternalServerError,
			code:     "ERR_STATE_TRANSACTION",
			message:  "error while executing state transaction: boom",
		},
		"transaction operation not supported": {
			err:      StateStore("mystore").TransactionOperationNotSupported(http.StatusBadRequest, "foo"),
			grpcCode: codes.Unimplemented,
			httpCode: http.StatusBadRequest,
			code:     "ERR_NOT_SUPPORTED_STATE_OPERATION",
			message:  "operation type foo not supported",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			kerr, ok := kiterrors.FromError(test.err)
			require.True(t, ok)
			assert.Equal(t, test.grpcCode, kerr.GrpcStatusCode())
			assert.Equal(t, test.httpCode, kerr.HTTPStatusCode())
			assert.Equal(t, test.code, kerr.ErrorCode())
			assert.Equal(t, "state", kerr.Category())

			st := kerr.GRPCStatus()
			assert.Equal(t, test.message, st.Message())
			require.Len(t, st.Details(), 2)

			resInfo, ok := st.Details()[0].(*errdetails.ResourceInfo)
			require.True(t, ok)
			assert.Equal(t, "state", resInfo.GetResourceType())
			assert.Equal(t, "mystore", resInfo.GetResourceName())

			errInfo, ok := st.Details()[1].(*errdetails.ErrorInfo)
			require.True(t, ok)
			assert.Equal(t, test.code, errInfo.GetReason())
			assert.Equal(t, kiterrors.Domain, errInfo.GetDomain())
		})
	}
}
