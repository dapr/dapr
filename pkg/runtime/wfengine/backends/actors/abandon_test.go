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

package actors

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/kit/logger"
)

// Test_AbandonWorkflowWorkItem_logLevel: the engine abandons a work item whose
// turn ended first, as when its key moved, and that is logged below warning
// level. Any other abandon still warns. Either way the turn is told.
// Not parallel: it swaps the package logger's output.
func Test_AbandonWorkflowWorkItem_logLevel(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	log.SetOutputLevel(logger.InfoLevel)
	t.Cleanup(func() {
		log.SetOutput(os.Stdout)
		log.SetOutputLevel(logger.InfoLevel)
	})

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	tests := map[string]struct {
		ctx   context.Context
		warns bool
	}{
		"the turn ended first": {ctx: ended},
		"the turn still runs":  {ctx: t.Context(), warns: true},
		"no context":           {warns: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			out.Reset()
			callback := make(chan bool, 1)
			wi := &backend.WorkflowWorkItem{
				InstanceID: "abandoned",
				Properties: map[string]any{todo.CallbackChannelProperty: callback},
				Context:    tc.ctx,
			}
			require.NoError(t, new(Actors).AbandonWorkflowWorkItem(t.Context(), wi))
			assert.False(t, <-callback)
			if tc.warns {
				assert.Contains(t, out.String(), "aborting workflow execution")
			} else {
				assert.NotContains(t, out.String(), "aborting workflow execution")
			}
		})
	}
}
