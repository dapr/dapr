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

package loadbalance

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(turnmoveslot))
}

// turnmoveslot fills every workflow turn slot of daprd 0
// (maxConcurrentWorkflowInvocations) with first turns that a raw worker on
// daprd 0 holds without answering. A worker then joins daprd 1, so placement
// moves about half of the held workflows' keys there: the placement round
// drains their turns on daprd 0, and they run again on daprd 1, where the new
// worker completes them. The raw worker then sends each moved workflow's held
// result to daprd 1, as a load balancer may. The drained turns' slots on
// daprd 0 must be freed, though the raw worker never answers on daprd 0: more
// workflows are started, some of whose keys stay on daprd 0, and every one
// must complete. A slot held until the worker's stream closes leaves daprd 0
// unable to run any of them.
//
// Placement decides which keys move, so the test holds a turn in each of
// many slots, and lets many workflows run after: at least one held key moves,
// and at least one later key stays on daprd 0, all but certainly; the test
// checks that one did.
type turnmoveslot struct {
	workflow *workflow.Workflow
}

const (
	// turnmoveslotSlots is daprd 0's maxConcurrentWorkflowInvocations, and
	// the number of first turns held.
	turnmoveslotSlots = 24
	// turnmoveslotLater is the number of workflows started after the move.
	turnmoveslotLater = 24
)

func (m *turnmoveslot) Setup(t *testing.T) []framework.Option {
	appID := uuid.NewString()
	m.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0,
			daprd.WithAppID(appID),
			daprd.WithConfigManifests(t, fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: turnmoveslot
spec:
  workflow:
    maxConcurrentWorkflowInvocations: %d
`, turnmoveslotSlots)),
		),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID)),
	)

	return []framework.Option{
		framework.WithProcesses(m.workflow),
	}
}

func (m *turnmoveslot) Run(t *testing.T, ctx context.Context) {
	m.workflow.WaitUntilRunning(t, ctx)

	conn0 := m.workflow.DaprN(0).GRPCConn(t, ctx)
	thub0 := protos.NewTaskHubSidecarServiceClient(conn0)
	thub1 := protos.NewTaskHubSidecarServiceClient(m.workflow.DaprN(1).GRPCConn(t, ctx))
	_, err := thub0.Hello(ctx, new(emptypb.Empty))
	require.NoError(t, err)

	done := func(wr *protos.WorkflowRequest, token string) *protos.WorkflowResponse {
		return &protos.WorkflowResponse{
			InstanceId:      wr.GetInstanceId(),
			CompletionToken: token,
			Actions: []*protos.WorkflowAction{{
				Id: 0,
				WorkflowActionType: &protos.WorkflowAction_CompleteWorkflow{
					CompleteWorkflow: &protos.CompleteWorkflowAction{
						WorkflowStatus: protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED,
						Result:         wrapperspb.String(`"` + workflow.DoneOutput + `"`),
					},
				},
			}},
		}
	}

	// The raw worker on daprd 0 holds the first turn of every "held-"
	// workflow, and answers every other turn at once.
	wctx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	stream, err := thub0.GetWorkItems(wctx, new(protos.GetWorkItemsRequest))
	require.NoError(t, err)
	var lock sync.Mutex
	held := make(map[string]*protos.WorkflowResponse)
	// ranOn0 counts the "later-" turns the raw worker on daprd 0 answered:
	// those whose keys stayed on daprd 0.
	var ranOn0 int
	go func() {
		for {
			wi, rerr := stream.Recv()
			if rerr != nil {
				return
			}
			req, ok := wi.GetRequest().(*protos.WorkItem_WorkflowRequest)
			if !ok {
				continue
			}
			wr := req.WorkflowRequest
			resp := done(wr, wi.GetCompletionToken())
			if strings.HasPrefix(wr.GetInstanceId(), "held-") {
				lock.Lock()
				held[wr.GetInstanceId()] = resp
				lock.Unlock()
				continue
			}
			if strings.HasPrefix(wr.GetInstanceId(), "later-") {
				lock.Lock()
				ranOn0++
				lock.Unlock()
			}
			//nolint:errcheck
			thub0.CompleteWorkflowTask(wctx, resp)
		}
	}()
	m.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	// With the fast path, starting a workflow runs its first turn inline and
	// waits for it, so each start runs on its own.
	cl := client.NewTaskHubGrpcClient(conn0, logger.New(t))
	start := func(id string) {
		go func() {
			//nolint:errcheck
			cl.ScheduleNewWorkflow(wctx, "turnmoveslot", api.WithInstanceID(api.InstanceID(id)))
		}()
	}
	for i := range turnmoveslotSlots {
		start(fmt.Sprintf("held-%d", i))
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		lock.Lock()
		defer lock.Unlock()
		assert.Len(c, held, turnmoveslotSlots)
	}, time.Second*10, time.Millisecond*10)

	// A worker joins daprd 1, so about half of the held workflows' keys
	// move there, and run again there.
	reg := m.workflow.RegistryN(1)
	require.NoError(t, reg.AddWorkflowN("turnmoveslot", func(*task.WorkflowContext) (any, error) {
		return workflow.DoneOutput, nil
	}))
	m.workflow.BackendClientN(t, ctx, 1)

	completed := func(_ assert.TestingT, id string) bool {
		meta, ferr := cl.FetchWorkflowMetadata(ctx, api.InstanceID(id))
		return ferr == nil && api.WorkflowMetadataIsComplete(meta)
	}
	var moved []string
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		moved = moved[:0]
		for i := range turnmoveslotSlots {
			if id := fmt.Sprintf("held-%d", i); completed(c, id) {
				moved = append(moved, id)
			}
		}
		assert.NotEmpty(c, moved, "no held workflow's key moved to daprd 1")
	}, time.Second*15, time.Millisecond*100)

	// The held results of the moved workflows reach daprd 1, the keys' new
	// owner, not daprd 0.
	for _, id := range moved {
		lock.Lock()
		resp := held[id]
		lock.Unlock()
		sctx, scancel := context.WithTimeout(ctx, time.Second*5)
		_, err = thub1.CompleteWorkflowTask(sctx, resp)
		scancel()
		require.NoError(t, err, "daprd 1 refused the held result of %s", id)
	}

	later := make([]string, turnmoveslotLater)
	for i := range later {
		later[i] = fmt.Sprintf("later-%d", i)
		start(later[i])
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var stalled []string
		for _, id := range later {
			if !completed(c, id) {
				stalled = append(stalled, id)
			}
		}
		assert.Empty(c, stalled, "workflows on daprd 0 found no free turn slot after their keys' turns moved away")
	}, time.Second*20, time.Millisecond*100)

	// Some of them ran on daprd 0, so its freed slots were used.
	lock.Lock()
	defer lock.Unlock()
	assert.Positive(t, ranOn0, "no later workflow's key stayed on daprd 0")
}
