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

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
)

func init() {
	suite.Register(new(schedule))
}

// schedule ensures another app cannot create the workflow schedule workflow
// on this app, which would start the workflows its input names under this
// app's identity.
type schedule struct {
	workflow *workflow.Workflow
}

func (s *schedule) Setup(t *testing.T) []framework.Option {
	s.workflow = workflow.New(t, workflow.WithMTLS(t))

	return []framework.Option{
		framework.WithProcesses(s.workflow),
	}
}

func (s *schedule) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)
	s.workflow.BackendClient(t, ctx)

	d := s.workflow.Dapr()
	other := d.InternalGRPCClient(t, ctx, s.workflow.Sentry(), "other-app", d.Namespace())

	data, err := proto.Marshal(&protos.CreateWorkflowInstanceRequest{
		StartEvent: &protos.HistoryEvent{
			EventType: &protos.HistoryEvent_ExecutionStarted{
				ExecutionStarted: &protos.ExecutionStartedEvent{
					Name:             "dapr.internal.schedule",
					WorkflowInstance: &protos.WorkflowInstance{InstanceId: "planted"},
				},
			},
		},
	})
	require.NoError(t, err)

	_, err = other.CallActor(ctx, internalv1pb.NewInternalInvokeRequest("CreateWorkflowInstance").
		WithActor(s.workflow.WorkflowActorType(0), "planted").
		WithData(data))
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	require.ErrorContains(t, err, "cannot create a workflow schedule")
}
