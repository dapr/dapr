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
package detached

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(duplicateaction))
}

// duplicateaction drives a worker that sends a detached spawn again for an
// event history already records, as an SDK does when its replay fails to
// match the recorded spawn (for example after a rerun changed the caller's
// instance ID). The runtime must ignore the second spawn.
type duplicateaction struct {
	workflow *workflow.Workflow
}

func (d *duplicateaction) Setup(t *testing.T) []framework.Option {
	d.workflow = workflow.New(t)
	return []framework.Option{
		framework.WithProcesses(d.workflow),
	}
}

func (d *duplicateaction) Run(t *testing.T, ctx context.Context) {
	d.workflow.WaitUntilRunning(t, ctx)
	worker := d.workflow.ConnectRawWorker(t, ctx)
	cl := d.workflow.ManagementClient(t, ctx)

	spawn := func(instanceID string) *protos.WorkflowAction {
		return &protos.WorkflowAction{
			Id: 0,
			WorkflowActionType: &protos.WorkflowAction_CreateDetachedWorkflow{
				CreateDetachedWorkflow: &protos.CreateDetachedWorkflowAction{
					InstanceId: instanceID,
					Name:       "Spawned",
				},
			},
		}
	}

	go func() {
		var callerTurns int
		for wi := range worker.Items() {
			wr := wi.GetWorkflowRequest()
			if wr == nil {
				continue
			}
			resp := workflow.CompletedResponse(wi)
			if wr.GetInstanceId() == "caller" {
				callerTurns++
				if callerTurns == 1 {
					// Spawn, then wait: the turn has no completion.
					resp.Actions = []*protos.WorkflowAction{spawn("spawned-first")}
				} else {
					// Event 0 is already a recorded spawn. Send it again
					// under another instance ID, then complete.
					resp.Actions[0].Id = 1
					resp.Actions = append([]*protos.WorkflowAction{spawn("spawned-again")}, resp.GetActions()...)
				}
			}
			//nolint:errcheck
			worker.Client().CompleteWorkflowTask(ctx, resp)
		}
	}()

	id := workflow.StartWorkflow(t, ctx, cl, "caller")
	_, err := cl.WaitForWorkflowCompletion(ctx, "spawned-first")
	require.NoError(t, err)

	require.NoError(t, cl.RaiseEvent(ctx, id, "continue"))
	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	require.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus())

	_, err = cl.FetchWorkflowMetadata(ctx, "spawned-again")
	require.ErrorIs(t, err, api.ErrInstanceNotFound)

	hist, err := cl.GetInstanceHistory(ctx, id)
	require.NoError(t, err)
	var created []string
	for _, e := range hist.GetEvents() {
		if dw := e.GetDetachedWorkflowInstanceCreated(); dw != nil {
			created = append(created, dw.GetInstanceId())
		}
	}
	assert.Equal(t, []string{"spawned-first"}, created)
}
