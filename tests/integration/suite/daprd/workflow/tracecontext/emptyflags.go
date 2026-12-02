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

package tracecontext

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(emptyflags))
}

// emptyflags ensures a workflow started by another app with a traceparent
// whose trace flags are empty runs, and does not stop the sidecar.
type emptyflags struct {
	workflow *workflow.Workflow
}

func (e *emptyflags) Setup(t *testing.T) []framework.Option {
	e.workflow = workflow.New(t,
		workflow.WithMTLS(t),
		workflow.WithAddOrchestrator(t, "wf", func(*task.OrchestrationContext) (any, error) {
			return "done", nil
		}),
	)

	return []framework.Option{
		framework.WithProcesses(e.workflow),
	}
}

func (e *emptyflags) Run(t *testing.T, ctx context.Context) {
	e.workflow.WaitUntilRunning(t, ctx)
	client := e.workflow.BackendClient(t, ctx)

	d := e.workflow.Dapr()
	other := d.InternalGRPCClient(t, ctx, e.workflow.Sentry(), "other-app", d.Namespace())

	data, err := proto.Marshal(&protos.CreateWorkflowInstanceRequest{
		StartEvent: &protos.HistoryEvent{
			EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{
					Name:                  "wf",
					OrchestrationInstance: &protos.OrchestrationInstance{InstanceId: "traced"},
					ParentTraceContext: &protos.TraceContext{
						TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-",
					},
				},
			},
		},
	})
	require.NoError(t, err)

	_, err = other.CallActor(ctx, internalv1pb.NewInternalInvokeRequest("CreateWorkflowInstance").
		WithActor("dapr.internal."+d.Namespace()+"."+d.AppID()+".workflow", "traced").
		WithData(data))
	require.NoError(t, err)

	meta, err := client.WaitForOrchestrationCompletion(ctx, "traced", api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, `"done"`, meta.GetOutput().GetValue())
}
