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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(bulkgetnotjson))
}

// bulkgetnotjson ensures that a value which is not JSON fails only its own key
// in an HTTP bulk get, and that the other keys are still returned.
type bulkgetnotjson struct {
	daprd *daprd.Daprd
}

func (b *bulkgetnotjson) Setup(t *testing.T) []framework.Option {
	secretsFile := filepath.Join(t.TempDir(), "secrets.json")
	require.NoError(t, os.WriteFile(secretsFile, []byte(`{"key":"00112233445566778899aabbccddeeff"}`), 0o600))

	b.daprd = daprd.New(t,
		daprd.WithInMemoryStateStore("plain"),
		daprd.WithResourceFiles(fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: secretstore
spec:
  type: secretstores.local.file
  version: v1
  metadata:
  - name: secretsFile
    value: '%s'
---
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: encrypted
spec:
  type: state.in-memory
  version: v1
  metadata:
  - name: primaryEncryptionKey
    secretKeyRef:
      name: key
auth:
  secretStore: secretstore
`, secretsFile)))

	return []framework.Option{
		framework.WithProcesses(b.daprd),
	}
}

func (b *bulkgetnotjson) Run(t *testing.T, ctx context.Context) {
	b.daprd.WaitUntilRunning(t, ctx)

	grpcClient := b.daprd.GRPCClient(t, ctx)
	httpClient := client.HTTP(t)

	for _, store := range []string{"plain", "encrypted"} {
		t.Run(store, func(t *testing.T) {
			_, err := grpcClient.SaveState(ctx, &rtv1.SaveStateRequest{
				StoreName: store,
				States: []*commonv1.StateItem{
					{Key: "object", Value: []byte(`{"name":"dapr"}`)},
					{Key: "text", Value: []byte("value1")},
					{Key: "binary", Value: []byte{0x00, 0xff, 0xfe}},
				},
			})
			require.NoError(t, err)

			url := fmt.Sprintf("http://%s/v1.0/state/%s/bulk", b.daprd.HTTPAddress(), store)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, url,
				strings.NewReader(`{"keys":["object","text","binary","missing"]}`))
			require.NoError(t, err)
			resp, err := httpClient.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

			var items []struct {
				Key   string          `json:"key"`
				Data  json.RawMessage `json:"data"`
				ETag  string          `json:"etag"`
				Error string          `json:"error"`
			}
			require.NoError(t, json.Unmarshal(body, &items), string(body))

			keys := make([]string, 0, len(items))
			for _, item := range items {
				keys = append(keys, item.Key)
				switch item.Key {
				case "object":
					assert.JSONEq(t, `{"name":"dapr"}`, string(item.Data))
					assert.NotEmpty(t, item.ETag)
					assert.Empty(t, item.Error)
				case "text", "binary":
					assert.Empty(t, item.Data, item.Key)
					assert.NotEmpty(t, item.ETag, item.Key)
					assert.Contains(t, item.Error, "not valid JSON", item.Key)
				case "missing":
					assert.Empty(t, item.Data)
					assert.Empty(t, item.Error)
				}
			}
			assert.ElementsMatch(t, []string{"object", "text", "binary", "missing"}, keys)
		})
	}
}
