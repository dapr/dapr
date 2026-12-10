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
package workflow

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/client"
)

// WaitForDetachedWorkflows waits for every detached workflow recorded in the
// history of id to complete, and returns their instance IDs in history
// order. Detached workflows start independently of the workflow that
// scheduled them, so a test that counts their runs must wait for them first.
func WaitForDetachedWorkflows(t *testing.T, ctx context.Context, cl *client.TaskHubGrpcClient, id api.InstanceID) []api.InstanceID {
	t.Helper()
	hist, err := cl.GetInstanceHistory(ctx, id)
	require.NoError(t, err)
	var ids []api.InstanceID
	for _, e := range hist.GetEvents() {
		dw := e.GetDetachedWorkflowInstanceCreated()
		if dw == nil {
			continue
		}
		detachedID := api.InstanceID(dw.GetInstanceId())
		_, err = cl.WaitForWorkflowCompletion(ctx, detachedID)
		require.NoError(t, err)
		ids = append(ids, detachedID)
	}
	return ids
}
