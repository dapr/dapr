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

package state

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/components-contrib/state"
	resiliencyV1alpha1 "github.com/dapr/dapr/pkg/apis/resiliency/v1alpha1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/kit/logger"
)

func retryKeys(reqs []state.SetRequest) []string {
	keys := make([]string, len(reqs))
	for i, r := range reqs {
		keys[i] = r.Key
	}
	return keys
}

// TestPerformBulkStoreOperationRetryReplaysFailedKeys checks that every retry
// replays exactly the keys reported as failed by the immediately preceding
// attempt. The accumulator must look each retry key up in the current (already
// filtered) request set, not in the original bulk request set.
func TestPerformBulkStoreOperationRetryReplaysFailedKeys(t *testing.T) {
	simulatedErr := errors.New("simulated")
	res := resiliency.FromConfigurations(logger.NewLogger("test"), &resiliencyV1alpha1.Resiliency{
		Spec: resiliencyV1alpha1.ResiliencySpec{
			Policies: resiliencyV1alpha1.Policies{
				Retries: map[string]resiliencyV1alpha1.Retry{
					"twoRetries": {
						MaxRetries:  new(2),
						MaxInterval: "100ms",
						Policy:      "constant",
						Duration:    "1ms",
					},
				},
			},
			Targets: resiliencyV1alpha1.Targets{
				Components: map[string]resiliencyV1alpha1.ComponentPolicyNames{
					"mystate": {
						Outbound: resiliencyV1alpha1.PolicyNames{
							Retry: "twoRetries",
						},
					},
				},
			},
		},
	})
	policyDef := res.ComponentOutboundPolicy("mystate", resiliency.Statestore)

	reqs := []state.SetRequest{
		{Key: "key1"},
		{Key: "key2"},
		{Key: "key3"},
	}

	attempts := 0
	err := PerformBulkStoreOperation(t.Context(), reqs, policyDef, state.BulkStoreOpts{},
		func(ctx context.Context, req *state.SetRequest) error {
			// Only the final, single-key retry reaches this path.
			require.Equal(t, "key2", req.Key, "second retry must replay the key that failed on the previous attempt")
			return nil
		},
		func(ctx context.Context, batch []state.SetRequest, opts state.BulkStoreOpts) error {
			attempts++
			switch attempts {
			case 1:
				require.Equal(t, []string{"key1", "key2", "key3"}, retryKeys(batch))
				// key1 succeeds; key2 and key3 fail and must be retried.
				return errors.Join(
					state.NewBulkStoreError("key2", simulatedErr),
					state.NewBulkStoreError("key3", simulatedErr),
				)
			case 2:
				require.Equal(t, []string{"key2", "key3"}, retryKeys(batch))
				// key3 succeeds; only key2 must be retried.
				return errors.Join(state.NewBulkStoreError("key2", simulatedErr))
			default:
				t.Fatalf("unexpected bulk attempt %d", attempts)
				return nil
			}
		},
	)
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
}
