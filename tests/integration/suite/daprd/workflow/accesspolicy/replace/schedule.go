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
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	suite.Register(new(schedule))
}

// schedule ensures an app allowed to schedule one workflow cannot use the
// instance ID of a finished instance of another workflow, which the create
// would replace.
type schedule struct {
	workflow *workflow.Workflow
}

func (s *schedule) Setup(t *testing.T) []framework.Option {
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

func (s *schedule) Run(t *testing.T, ctx context.Context) {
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

	require.NoError(t, create("report-1"))

	err = create("payroll-1")
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)

	meta, err := client.FetchWorkflowMetadata(ctx, id, api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, "Payroll", meta.GetName())
	assert.Equal(t, `"paid"`, meta.GetOutput().GetValue())
}
