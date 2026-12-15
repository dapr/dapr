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

package tags

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
)

// The parent's tags in every case, and what a child that names team and
// tenant inherits from them.
var (
	parentTags = map[string]string{"team": "payments", "tenant": "acme", "region": "eu"}
	inherited  = map[string]string{"team": "payments", "tenant": "acme"}
)

// waitCompleted waits for id to finish and requires that it completed.
func waitCompleted(t *testing.T, ctx context.Context, cl *client.TaskHubGrpcClient, id api.InstanceID) {
	t.Helper()
	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	require.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), "instance %s", id)
}

// startEvent is the event that started id's current run.
func startEvent(t *testing.T, ctx context.Context, cl *client.TaskHubGrpcClient, id api.InstanceID) *protos.ExecutionStartedEvent {
	t.Helper()
	hist, err := cl.GetInstanceHistory(ctx, id)
	require.NoError(t, err)
	for _, e := range hist.GetEvents() {
		if es := e.GetExecutionStarted(); es != nil {
			return es
		}
	}
	require.FailNow(t, "no start event", "instance %s", id)
	return nil
}

// childrenCreated is the events in id's history that started a child, by the
// child's instance ID.
func childrenCreated(t *testing.T, ctx context.Context, cl *client.TaskHubGrpcClient, id api.InstanceID) map[string]*protos.HistoryEvent {
	t.Helper()
	hist, err := cl.GetInstanceHistory(ctx, id)
	require.NoError(t, err)
	created := make(map[string]*protos.HistoryEvent)
	for _, e := range hist.GetEvents() {
		if c := e.GetChildWorkflowInstanceCreated(); c != nil {
			created[c.GetInstanceId()] = e
		}
	}
	return created
}
