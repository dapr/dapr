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
)

func init() {
	suite.Register(new(stream))
}

const (
	injection = "TEST INJECTION: holding the stream of workflow"
	// The built-in retry policy logs this line each time it waits 1s for its
	// next call.
	policyRetry = "Error processing operation DaprBuiltInActorNotFoundRetries"
)

// stream checks that the start and the completion waits of a workflow do not
// stall when they get the workflow actor just before the actor deactivates.
// The turn that completes a workflow deactivates its actor. The fault
// injection holds the stream of both waits until the deactivation retires
// the actor, so the actor lock refuses the streams as closed. The router must
// then call the new actor at once. Before the fix, the router called it again
// only after the 1s interval of the built-in retry policy. A workflow with a
// 1s retention was purged in that interval, and the completion wait then
// never returned.
type stream struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
}

func (s *stream) Setup(t *testing.T) []framework.Option {
	s.logline = logline.New(t, logline.WithCaptureAll())

	s.workflow = workflow.New(t,
		workflow.WithClusteredDeployment(false),
		workflow.WithDaprdOptions(0, daprd.WithExecOptions(
			exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_HOLD_STREAMS_UNTIL_RETIRED", "2"),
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
	worker := s.workflow.ConnectRawWorker(t, ctx)
	cl := s.workflow.ManagementClient(t, ctx)

	const id = api.InstanceID("deactivate-stream")
	startCh := make(chan error, 1)
	go func() {
		_, err := cl.ScheduleNewWorkflow(ctx, string(id), api.WithInstanceID(id))
		startCh <- err
	}()
	item := worker.NextWorkflowItem(t)

	type result struct {
		status protos.OrchestrationStatus
		err    error
	}
	waitCh := make(chan result, 1)
	go func() {
		meta, err := cl.WaitForWorkflowCompletion(ctx, id)
		waitCh <- result{status: meta.GetRuntimeStatus(), err: err}
	}()

	// Both waits are held until the actor is retired.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 2, s.logline.Count(injection))
	}, 5*time.Second, 10*time.Millisecond)

	// The actor refuses the waits after this call starts.
	retries := s.logline.Count(policyRetry)
	_, err := worker.Client().CompleteWorkflowTask(ctx, workflow.CompletedResponse(item))
	require.NoError(t, err)

	select {
	case err = <-startCh:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the workflow start was not answered")
	}
	select {
	case res := <-waitCh:
		require.NoError(t, res.err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, res.status)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the wait for completion did not return")
	}

	// The waits returned, so a policy retry would be logged by now.
	assert.Equal(t, retries, s.logline.Count(policyRetry),
		"the waits must call the new actor at once, not after the 1s interval of the retry policy")
}
