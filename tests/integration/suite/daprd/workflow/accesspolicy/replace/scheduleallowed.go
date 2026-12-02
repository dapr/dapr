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

package replace

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(scheduleallowed))
}

// scheduleallowed ensures an app allowed to schedule one workflow and to
// purge another can still reuse the instance ID of a finished instance of
// the other.
type scheduleallowed struct {
	workflow *workflow.Workflow
}

func (s *scheduleallowed) Setup(t *testing.T) []framework.Option {
	s.workflow = workflow.New(t,
		workflow.WithMTLS(t),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID("bank"),
			daprd.WithResourceFiles(`
apiVersion: dapr.io/v1alpha1
kind: WorkflowAccessPolicy
metadata:
  name: bank
scopes:
- bank
spec:
  rules:
  - callers:
    - appID: reports
    workflows:
    - name: Report
      operations: [schedule]
    - name: Payroll
      operations: [purge]
`),
		),
		workflow.WithAddOrchestrator(t, "Payroll", func(*task.WorkflowContext) (any, error) {
			return resultPaid, nil
		}),
		workflow.WithAddOrchestrator(t, "Report", func(*task.WorkflowContext) (any, error) {
			return "report", nil
		}),
	)

	return []framework.Option{
		framework.WithProcesses(s.workflow),
	}
}

func (s *scheduleallowed) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)
	client := s.workflow.BackendClient(t, ctx)

	id, err := client.ScheduleNewWorkflow(ctx, "Payroll", api.WithInstanceID("payroll-1"))
	require.NoError(t, err)
	_, err = client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)

	d := s.workflow.Dapr()
	reports := d.InternalGRPCClient(t, ctx, s.workflow.Sentry(), "reports", d.Namespace())

	create := func(instanceID string) error {
		data, merr := proto.Marshal(&protos.CreateWorkflowInstanceRequest{
			StartEvent: &protos.HistoryEvent{
				EventType: &protos.HistoryEvent_ExecutionStarted{
					ExecutionStarted: &protos.ExecutionStartedEvent{
						Name:             "Report",
						WorkflowInstance: &protos.WorkflowInstance{InstanceId: instanceID},
					},
				},
			},
		})
		require.NoError(t, merr)
		_, cerr := reports.CallActor(ctx, internalv1pb.NewInternalInvokeRequest("CreateWorkflowInstance").
			WithActor(s.workflow.WorkflowActorType(0), instanceID).
			WithData(data))
		return cerr
	}

	require.NoError(t, create("payroll-1"))

	meta, err := client.WaitForWorkflowCompletion(ctx, id, api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, "Report", meta.GetName())
	assert.Equal(t, `"report"`, meta.GetOutput().GetValue())
}
