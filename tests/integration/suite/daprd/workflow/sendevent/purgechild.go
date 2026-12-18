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

package sendevent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/ptr"
)

func init() {
	suite.Register(new(purgechild))
}

// purgechild completes a child workflow on another app with an event still
// owed to an app that does not exist. A recursive purge of its parent reaches
// the child through the recursive purge method and is refused, so the owed
// event is not dropped.
type purgechild struct {
	workflow *workflow.Workflow
}

func (p *purgechild) Setup(t *testing.T) []framework.Option {
	p.workflow = workflow.New(t, workflow.WithDaprds(2))
	return []framework.Option{framework.WithProcesses(p.workflow)}
}

func (p *purgechild) Run(t *testing.T, ctx context.Context) {
	p.workflow.WaitUntilRunning(t, ctx)
	parentW := p.workflow.ConnectRawWorkerN(t, ctx, 0)
	childW := p.workflow.ConnectRawWorkerN(t, ctx, 1)
	childApp := p.workflow.DaprN(1).AppID()

	cl := p.workflow.ManagementClientN(t, ctx, 0)
	parent := workflow.StartWorkflow(t, ctx, cl, "purgechild-parent")
	parentW.Answer(t, ctx, parentW.NextWorkflowItemFor(t, string(parent)),
		&protos.WorkflowAction{
			Id: 0,
			WorkflowActionType: &protos.WorkflowAction_CreateChildWorkflow{CreateChildWorkflow: &protos.CreateChildWorkflowAction{
				InstanceId: "purgechild-child",
				Name:       "purgechild-child",
			}},
			Router: &protos.TaskRouter{SourceAppID: p.workflow.DaprN(0).AppID(), TargetAppID: ptr.Of(childApp)},
		})

	childW.Answer(t, ctx, childW.NextWorkflowItemFor(t, "purgechild-child"),
		workflow.SendEventAction(0, "purgechild-target", "ping", `"never"`, &protos.TaskRouter{
			SourceAppID: childApp,
			TargetAppID: ptr.Of("sendevent-purgechild-ghost-app"),
		}),
		workflow.CompleteAction(1, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED))

	parentW.Answer(t, ctx, parentW.NextWorkflowItemFor(t, string(parent)),
		workflow.CompleteAction(1, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED))
	meta, err := cl.WaitForWorkflowCompletion(ctx, parent)
	require.NoError(t, err)
	require.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	require.True(t, p.workflow.HasOutbox(t, ctx, "purgechild-child"), "the child still owes its event")

	require.ErrorContains(t, cl.PurgeWorkflowState(ctx, parent, api.WithRecursivePurge(true)), api.ErrNotCompleted.Error(),
		"a recursive purge must not drop an event the child still owes")
	require.True(t, p.workflow.HasOutbox(t, ctx, "purgechild-child"))
}
