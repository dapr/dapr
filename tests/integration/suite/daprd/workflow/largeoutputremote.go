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
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(largeoutputremote))
}

// largeoutputremote runs two daprds of one app without --max-body-size, and a
// workflow with a 6 MiB output. It waits for the workflow on both daprds. The
// daprd that does not host the workflow actor reads the status from the other
// daprd over the remote actor stream. That stream used the 4 MiB receive limit
// of grpc-go, so daprd returned ResourceExhausted, the client retried, and the
// wait never completed.
type largeoutputremote struct {
	workflow *workflow.Workflow
}

func (l *largeoutputremote) Setup(t *testing.T) []framework.Option {
	appID := uuid.NewString()
	l.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID)),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID)),
	)

	return []framework.Option{
		framework.WithProcesses(l.workflow),
	}
}

func (l *largeoutputremote) Run(t *testing.T, ctx context.Context) {
	l.workflow.WaitUntilRunning(t, ctx)

	const payloadSize = 6 << 20
	largeOutput := strings.Repeat("x", payloadSize)

	for i := range 2 {
		require.NoError(t, l.workflow.RegistryN(i).AddWorkflowN("large-output", func(*task.WorkflowContext) (any, error) {
			return largeOutput, nil
		}))
	}

	clients := []*client.TaskHubGrpcClient{
		l.workflow.BackendClientN(t, ctx, 0),
		l.workflow.BackendClientN(t, ctx, 1),
	}

	id, err := clients[0].ScheduleNewWorkflow(ctx, "large-output")
	require.NoError(t, err)

	// The workflow actor is on one of the two daprds, so one of these waits
	// reads the status from the other daprd.
	for i, c := range clients {
		metadata, err := c.WaitForWorkflowCompletion(ctx, id, api.WithFetchPayloads(true))
		require.NoError(t, err, "daprd %d", i)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, metadata.GetRuntimeStatus(), "daprd %d", i)
		// The output is a JSON string, so it has two quotes.
		assert.Len(t, metadata.GetOutput().GetValue(), payloadSize+2, "daprd %d", i)
	}
}
