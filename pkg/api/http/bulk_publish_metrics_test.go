//go:build unit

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
	"errors"
	"net/http"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/components-contrib/pubsub"
	"github.com/dapr/dapr/pkg/api/universal"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	"github.com/dapr/dapr/pkg/healthz"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	runtimePubsub "github.com/dapr/dapr/pkg/runtime/pubsub"
	daprt "github.com/dapr/dapr/pkg/testing"
)

func TestBulkPublishEgressMetrics(t *testing.T) {
	tests := []struct {
		name              string
		entries, failures int
		operationFailed   bool
		published         float64
	}{
		{name: "success", entries: 4, published: 4},
		{name: "partial results", entries: 4, failures: 2, operationFailed: true, published: 2},
		{name: "partial results without operation error", entries: 4, failures: 2, published: 2},
		{name: "all entries failed", entries: 4, failures: 4, operationFailed: true},
		{name: "operation failed without entry results", entries: 4, operationFailed: true},
		{name: "empty batch"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meter := diag.NewComponentMetricsTestMeter(t)
			testAPI := &api{
				healthz: healthz.New(),
				universal: universal.New(universal.Options{
					AppID:     "test",
					CompStore: compstore.New(),
				}),
				pubsubAdapter: &daprt.MockPubSubAdapter{
					BulkPublishFn: func(_ context.Context, req *pubsub.BulkPublishRequest) (pubsub.BulkPublishResponse, error) {
						result := pubsub.BulkPublishResponse{}
						for _, entry := range req.Entries[:tc.failures] {
							result.FailedEntries = append(result.FailedEntries, pubsub.BulkPublishResponseFailedEntry{
								EntryId: entry.EntryId,
								Error:   errors.New("component publish failed"),
							})
						}
						if tc.operationFailed {
							return result, errors.New("component operation failed")
						}
						return result, nil
					},
				},
			}
			mock := daprt.MockPubSub{}
			mock.On("Features").Return([]pubsub.Feature{})
			testAPI.universal.CompStore().AddPubSub("mypub", &runtimePubsub.PubsubItem{Component: &mock})
			server := newFakeHTTPServer()
			t.Cleanup(server.Shutdown)
			server.StartServer(testAPI.constructPubSubEndpoints(), nil)

			entries := make([]bulkPublishMessageEntry, tc.entries)
			for i := range entries {
				entries[i] = bulkPublishMessageEntry{
					EntryID:     strconv.Itoa(i),
					Event:       "event",
					ContentType: "text/plain",
				}
			}
			body, err := json.Marshal(entries)
			require.NoError(t, err)
			resp := server.DoRequest("POST", apiVersionV1+"/publish/bulk/mypub/orders", body, nil)
			if tc.operationFailed {
				require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			} else {
				require.Equal(t, http.StatusNoContent, resp.StatusCode)
			}
			diag.RequireBulkPubsubEgressMetrics(t, meter, "mypub", "orders", !tc.operationFailed, tc.published)
		})
	}
}
