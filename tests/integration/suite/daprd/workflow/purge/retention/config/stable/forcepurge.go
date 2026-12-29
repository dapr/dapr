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

package stable

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(forcepurge))
}

// forcepurge: force purging a signed instance whose state no longer loads
// whole, because a declared signature row is missing, still deletes its
// retention row.
type forcepurge struct {
	workflow *workflow.Workflow
}

func (f *forcepurge) Setup(t *testing.T) []framework.Option {
	f.workflow = workflow.New(t,
		workflow.WithHistorySigning(t),
		workflow.WithDaprdOptions(0, fworkflow.RetentionPolicy(t, `      anyTerminal: "1h"
`)),
	)
	return []framework.Option{framework.WithProcesses(f.workflow)}
}

func (f *forcepurge) Run(t *testing.T, ctx context.Context) {
	f.workflow.WaitUntilRunning(t, ctx)

	require.NoError(t, f.workflow.Registry().AddWorkflowN("done", func(*task.WorkflowContext) (any, error) {
		return nil, nil
	}))
	cl := f.workflow.BackendClient(t, ctx)

	id, err := cl.ScheduleNewWorkflow(ctx, "done", api.WithInstanceID("stable-forcepurge"))
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)

	retentionKey := "||" + string(id) + "||retention"
	hasRetentionRow := func() bool {
		return slices.ContainsFunc(f.workflow.DB().StateKeys(t, ctx), func(key string) bool {
			return strings.HasSuffix(key, retentionKey)
		})
	}
	require.True(t, hasRetentionRow(), "the completing save records the retention decision")

	f.workflow.DB().DeleteStateKeys(t, ctx, "%||"+string(id)+"||signature-000000")

	require.NoError(t, cl.PurgeWorkflowState(ctx, id, api.WithForcePurge(true)))
	assert.False(t, hasRetentionRow(), "force purge left the retention row behind")
}
