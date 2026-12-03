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

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
	"github.com/dapr/kit/ptr"
)

func init() {
	suite.Register(new(activity))
}

// activity ensures an activity dispatched by another app with a traceparent
// whose trace flags are empty runs, and does not stop the sidecar.
type activity struct {
	workflow *workflow.Workflow
	ran      chan struct{}
}

func (a *activity) Setup(t *testing.T) []framework.Option {
	a.ran = make(chan struct{}, 10)
	a.workflow = workflow.New(t,
		workflow.WithMTLS(t),
		workflow.WithAddActivity(t, "act", func(task.ActivityContext) (any, error) {
			a.ran <- struct{}{}
			return nil, nil
		}),
	)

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
				TaskScheduled: &protos.TaskScheduledEvent{
					Name: "act",
					ParentTraceContext: &protos.TraceContext{
						TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-",
					},
				},
			},
		},
	})
	require.NoError(t, err)

	_, err = other.CallActor(ctx, internalv1pb.NewInternalInvokeRequest("Execute").
		WithActor(a.workflow.ActivityActorType(0), "wf-1::0::0").
		WithData(data))
	require.NoError(t, err)

	select {
	case <-a.ran:
	case <-ctx.Done():
		require.Fail(t, "activity did not run")
	}

	d.HTTPGet2xx(t, ctx, "/v1.0/healthz")
}
