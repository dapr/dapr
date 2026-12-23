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
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(encryption))
}

// encryption ensures that a value written to an encrypted state store by
// ExecuteStateTransaction is read back byte for byte.
type encryption struct {
	daprd *daprd.Daprd
}

func (e *encryption) Setup(t *testing.T) []framework.Option {
	secretsFile := filepath.Join(t.TempDir(), "secrets.json")
	require.NoError(t, os.WriteFile(secretsFile, []byte(`{"key":"00112233445566778899aabbccddeeff"}`), 0o600))

	secretStore := fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: secretstore
spec:
  type: secretstores.local.file
  version: v1
  metadata:
  - name: secretsFile
    value: '%s'
`, secretsFile)

	stateStore := `apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mystore
spec:
  type: state.in-memory
  version: v1
  metadata:
  - name: primaryEncryptionKey
    secretKeyRef:
      name: key
auth:
  secretStore: secretstore
`

	e.daprd = daprd.New(t, daprd.WithResourceFiles(secretStore, stateStore))

	return []framework.Option{
		framework.WithProcesses(e.daprd),
	}
}

func (e *encryption) Run(t *testing.T, ctx context.Context) {
	e.daprd.WaitUntilRunning(t, ctx)

	client := e.daprd.GRPCClient(t, ctx)
	value := []byte{0x00, 0xff, 0xfe, 0x80, '"', '\n'}

	_, err := client.ExecuteStateTransaction(ctx, &rtv1.ExecuteStateTransactionRequest{
		StoreName: "mystore",
		Operations: []*rtv1.TransactionalStateOperation{{
			OperationType: "upsert",
			Request:       &commonv1.StateItem{Key: "bin", Value: value},
		}},
	})
	require.NoError(t, err)

	resp, err := client.GetState(ctx, &rtv1.GetStateRequest{StoreName: "mystore", Key: "bin"})
	require.NoError(t, err)
	assert.Equal(t, value, resp.GetData())

	bulk, err := client.GetBulkState(ctx, &rtv1.GetBulkStateRequest{StoreName: "mystore", Keys: []string{"bin"}})
	require.NoError(t, err)
	require.Len(t, bulk.GetItems(), 1)
	assert.Empty(t, bulk.GetItems()[0].GetError())
	assert.Equal(t, value, bulk.GetItems()[0].GetData())
}
