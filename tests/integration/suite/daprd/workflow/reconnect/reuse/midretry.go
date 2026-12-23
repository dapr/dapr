/*
Copyright 2025 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://wwb.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package reuse

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(midretry))
}

type midretry struct {
	workflow                  *workflow.Workflow
	middleExecutionCalls      atomic.Int64
	a1Calls                   atomic.Int64
	a2Calls                   atomic.Int64
	middleExecutionReached    chan struct{}
	middleExecutionReachedAck chan struct{}
}

func (a *midretry) Setup(t *testing.T) []framework.Option {
	a.workflow = workflow.New(t)
	a.middleExecutionReached = make(chan struct{}, 1)
	a.middleExecutionReachedAck = make(chan struct{}, 1)

	return []framework.Option{
		framework.WithProcesses(a.workflow),
	}
}

func (a *midretry) Run(t *testing.T, ctx context.Context) {
	a.workflow.WaitUntilRunning(t, ctx)

	worker1Ctx, worker1Cancel := context.WithCancel(ctx)

	a.workflow.Registry().AddWorkflowN("foo", func(ctx *task.WorkflowContext) (any, error) {
		err := ctx.CallActivity("a1").Await(nil)
		if err != nil {
			return nil, err
		}

		a.middleExecutionCalls.Add(1)
		if a.middleExecutionCalls.Load() == 1 {
			close(a.middleExecutionReached)
			<-a.middleExecutionReachedAck
		}

		err = ctx.CallActivity("a2").Await(nil)
		if err != nil {
			return nil, err
		}
		return nil, nil
	})
	a.workflow.Registry().AddActivityN("a1", func(c task.ActivityContext) (any, error) {
		a.a1Calls.Add(1)
		return "", nil
	})
	a.workflow.Registry().AddActivityN("a2", func(c task.ActivityContext) (any, error) {
		a.a2Calls.Add(1)
		return "", nil
	})

	client := client.NewTaskHubGrpcClient(a.workflow.Dapr().GRPCConn(t, ctx), logger.New(t))

	require.NoError(t, client.StartWorkItemListener(worker1Ctx, a.workflow.Registry()))
	t.Cleanup(worker1Cancel)

	// verify worker is connected by checking the expected registered actors
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Len(c, a.workflow.Dapr().GetMetadata(t, ctx).ActorRuntime.ActiveActors, a.workflow.ActorTypesCount())
	}, time.Second*10, time.Millisecond*10)

	// The workflow parks a turn on the test's ack below. A plain schedule
	// waits for the start through the workflow actor, which queues behind
	// that parked turn when a1 finishes first: a deadlock. A start time
	// makes the schedule return without that wait.
	id, err := client.ScheduleNewWorkflow(ctx, "foo", api.WithStartTime(time.Now()))
	require.NoError(t, err)

	<-a.middleExecutionReached

	// start another worker so the actors don't get deactivated
	require.NoError(t, client.StartWorkItemListener(ctx, a.workflow.Registry()))

	// verify we have 2 connected workers
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 2, a.workflow.Dapr().GetMetadata(t, ctx).Workflows.ConnectedWorkers)
	}, time.Second*10, time.Millisecond*10)

	// stop first worker
	worker1Cancel()
	// verify one worker disconnected
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 1, a.workflow.Dapr().GetMetadata(t, ctx).Workflows.ConnectedWorkers)
	}, time.Second*10, time.Millisecond*10)

	close(a.middleExecutionReachedAck)

	// verify a worker is still connected by checking the expected registered actors
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Len(c, a.workflow.Dapr().GetMetadata(t, ctx).ActorRuntime.ActiveActors, a.workflow.ActorTypesCount())
	}, time.Second*10, time.Millisecond*10)

	meta, err := client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, api.RUNTIME_STATUS_COMPLETED.String(), meta.GetRuntimeStatus().String())

	assert.Equal(t, int64(1), a.a1Calls.Load())
	assert.Equal(t, int64(1), a.a2Calls.Load())
}
