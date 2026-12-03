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

package builtin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
)

func init() {
	suite.Register(new(rerunsameapp))
}

// rerunsameapp ensures the app which hosts a workflow daprd implements is not
// refused when it reruns one itself.
type rerunsameapp struct {
	workflow *workflow.Workflow
}

func (r *rerunsameapp) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithMTLS(t))

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *rerunsameapp) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)
	client := r.workflow.BackendClient(t, ctx)

	id, err := client.ScheduleNewWorkflow(ctx, "dapr.internal.mcp.payments.CallTool.transfer", api.WithInstanceID("builtin-1"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)

	// The instance failed before it scheduled anything, so there is no event
	// to rerun from: what matters is that the rerun is not refused.
	_, err = client.RerunWorkflowFromEvent(ctx, id, 0)
	assert.NotEqual(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
}
