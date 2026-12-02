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

package rerun

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(childidtaken))
}

// childidtaken ensures a rerun is refused, and replaces nothing, when a
// finished workflow already has the instance ID the rerun gives its child.
type childidtaken struct {
	workflow *workflow.Workflow
}

func (c *childidtaken) Setup(t *testing.T) []framework.Option {
	c.workflow = workflow.New(t)

	return []framework.Option{
		framework.WithProcesses(c.workflow),
	}
}

func (c *childidtaken) Run(t *testing.T, ctx context.Context) {
	c.workflow.WaitUntilRunning(t, ctx)

	c.workflow.Registry().AddOrchestratorN("Order", func(ctx *task.OrchestrationContext) (any, error) {
		return "checked", ctx.CallSubOrchestrator("Check").Await(nil)
	})
	c.workflow.Registry().AddOrchestratorN("Check", func(*task.OrchestrationContext) (any, error) {
		return "APPROVED", nil
	})
	c.workflow.Registry().AddOrchestratorN("Payment", func(ctx *task.OrchestrationContext) (any, error) {
		_ = ctx.WaitForSingleEvent("settle", time.Hour).Await(nil)
		return "paid", nil
	})
	client := c.workflow.BackendClient(t, ctx)

	_, err := client.ScheduleNewOrchestration(ctx, "Order", api.WithInstanceID("order-1"))
	require.NoError(t, err)
	_, err = client.WaitForOrchestrationCompletion(ctx, "order-1")
	require.NoError(t, err)

	// The ID a rerun of order-1 as order-2 gives its child.
	_, err = client.ScheduleNewOrchestration(ctx, "Payment", api.WithInstanceID("order-2:0000"))
	require.NoError(t, err)
	require.NoError(t, client.RaiseEvent(ctx, "order-2:0000", "settle"))
	_, err = client.WaitForOrchestrationCompletion(ctx, "order-2:0000")
	require.NoError(t, err)

	_, err = client.RerunWorkflowFromEvent(ctx, "order-1", 0, api.WithRerunNewInstanceID("order-2"))
	require.Error(t, err)
	assert.Equal(t, codes.AlreadyExists.String(), status.Code(err).String(), err)

	meta, err := client.FetchOrchestrationMetadata(ctx, "order-2:0000", api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, "Payment", meta.GetName())
	assert.Equal(t, `"paid"`, meta.GetOutput().GetValue())

	_, err = client.FetchOrchestrationMetadata(ctx, "order-2")
	require.Error(t, err)
}
