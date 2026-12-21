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

package deactivate

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(stream))
}

const (
	injection = "TEST INJECTION: holding the stream of workflow"
	closedErr = "failed to invoke stream for workflow 'deactivate-stream': actor is closed"
	// The router logs this line when it calls the new actor at once.
	retriedAtOnce = "calling the current actor: " + closedErr
	// The built-in retry policy logs this line before it waits 1s for its
	// next call.
	policyRetry = "Error for operation DaprBuiltInActorNotFoundRetries was: " + closedErr
)

// stream checks that a wait on a workflow does not stall when it gets the
// workflow actor just before the actor deactivates. The turn that completes a
// workflow deactivates its actor. The fault injection holds the stream of the
// start wait (ScheduleNewWorkflow waits for the start) until the deactivation
// retires the actor, so the actor lock refuses the stream as closed. The
// router must then call the new actor at once. Before the fix, the router
// called it again only after the 1s interval of the built-in retry policy. A
// workflow with a 1s retention was purged in that interval, and a completion
// wait then never returned.
//
// Only one stream is held. Two held streams would both retry on the new
// actor, and the first one deactivates it again, because the workflow is
// complete. The second one could then wait for the policy as before.
//
// The workflow does not complete until the test releases it, once the start
// wait is held, so the wait reaches the actor before the actor deactivates.
type stream struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
	release  chan struct{}
}

func (s *stream) Setup(t *testing.T) []framework.Option {
	s.logline = logline.New(t, logline.WithCaptureAll())
	s.release = make(chan struct{})

	s.workflow = workflow.New(t,
		workflow.WithClusteredDeployment(false),
		workflow.WithAddOrchestrator(t, "deactivate-stream", func(*task.WorkflowContext) (any, error) {
			<-s.release
			return nil, nil
		}),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(
			exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_HOLD_STREAMS_UNTIL_RETIRED", "1"),
			exec.WithStdout(s.logline.Stdout()),
			exec.WithStderr(s.logline.Stderr()),
		)),
	)

	return []framework.Option{
		framework.WithProcesses(s.logline, s.workflow),
	}
}

func (s *stream) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)
	cl := s.workflow.BackendClient(t, ctx)
	complete := sync.OnceFunc(func() { close(s.release) })
	t.Cleanup(complete)

	const id = api.InstanceID("deactivate-stream")
	startCh := make(chan error, 1)
	go func() {
		_, err := cl.ScheduleNewWorkflow(ctx, string(id), api.WithInstanceID(id))
		startCh <- err
	}()

	// The start wait is held until the actor is retired.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 1, s.logline.Count(injection))
	}, 5*time.Second, 10*time.Millisecond)

	// The workflow completes, and the actor refuses the start wait.
	complete()

	select {
	case err := <-startCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the workflow start was not answered")
	}

	// The router logged the immediate call before the start returned. A
	// policy retry would be logged by now too.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 1, s.logline.Count(retriedAtOnce))
	}, 5*time.Second, 10*time.Millisecond)
	assert.Zero(t, s.logline.Count(policyRetry),
		"the start wait must call the new actor at once, not after the 1s interval of the retry policy")

	meta, err := cl.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
}
