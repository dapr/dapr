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

package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/durabletask-go/backend"
)

// Test_runWorkflow_workItemEndsWithTurn: the work item a turn schedules
// carries the turn's context, so the engine stops waiting for the worker's
// result, and frees the work item's slot, once the turn ends, as when a
// placement round drains it because the workflow's key moved.
func Test_runWorkflow_workItemEndsWithTurn(t *testing.T) {
	t.Parallel()

	wictx := make(chan context.Context, 1)
	o, _ := durableTurn(t, func(wi *backend.WorkflowWorkItem) bool {
		wictx <- wi.Context
		return true
	}, func(context.Context) error { return nil })

	ctx, cancel := context.WithCancel(t.Context())
	_, err := o.runWorkflow(ctx, &actorapi.Reminder{Name: "new-event-turn-context"})
	require.NoError(t, err)

	got := <-wictx
	require.NotNil(t, got, "the work item carries no context")
	require.NoError(t, got.Err())
	cancel()
	select {
	case <-got.Done():
	case <-time.After(5 * time.Second):
		require.Fail(t, "the work item's context did not end with the turn")
	}
}

// Test_runWorkflow_endedTurnReturnsItsContextError: the turn's context ends
// while the work item is queued, so the engine abandons the work item, and
// both the turn's end and the abandon are ready when the turn waits. The turn
// returns its context's error, not an engine abort.
func Test_runWorkflow_endedTurnReturnsItsContextError(t *testing.T) {
	t.Parallel()

	for range 30 {
		ctx, cancel := context.WithCancel(t.Context())
		o, _ := durableTurn(t, func(*backend.WorkflowWorkItem) bool {
			cancel()
			return false
		}, func(context.Context) error { return nil })

		_, err := o.runWorkflow(ctx, &actorapi.Reminder{Name: "new-event-turn-context"})
		require.ErrorIs(t, err, context.Canceled, "an ended turn was taken for an engine abort")
		cancel()
	}
}
