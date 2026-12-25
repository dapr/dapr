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
	"github.com/dapr/kit/ptr"
)

func init() {
	suite.Register(new(activity))
}

// activity ensures another app cannot execute an activity daprd implements,
// such as the tool call of an MCPServer, without the workflow that wraps it.
type activity struct {
	workflow *workflow.Workflow
}

func (a *activity) Setup(t *testing.T) []framework.Option {
	a.workflow = workflow.New(t, workflow.WithMTLS(t))

	return []framework.Option{
		framework.WithProcesses(a.workflow),
	}
}

func (a *activity) Run(t *testing.T, ctx context.Context) {
	a.workflow.WaitUntilRunning(t, ctx)
	a.workflow.BackendClient(t, ctx)

	d := a.workflow.Dapr()
	other := d.InternalGRPCClient(t, ctx, a.workflow.Sentry(), "other-app", d.Namespace())

	data, err := proto.Marshal(&protos.ActivityInvocation{
		HistoryEvent: &protos.HistoryEvent{
			EventId: 0,
			Router:  &protos.TaskRouter{SourceAppID: "other-app", TargetAppID: ptr.Of(d.AppID())},
			EventType: &protos.HistoryEvent_TaskScheduled{
				TaskScheduled: &protos.TaskScheduledEvent{Name: "dapr.internal.mcp.payments.call-tool"},
			},
		},
	})
	require.NoError(t, err)

	_, err = other.CallActor(ctx, internalv1pb.NewInternalInvokeRequest("Execute").
		WithActor(a.workflow.ActivityActorType(0), "wf-1::0::0").
		WithData(data))
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	require.ErrorContains(t, err, "cannot execute the built-in activity")
}
