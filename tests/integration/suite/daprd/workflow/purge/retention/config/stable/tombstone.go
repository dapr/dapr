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

package stable

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/state/errors"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/log"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(tombstone))
}

const (
	tombstoneBefore = `
apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: wftombstone
spec:
  workflow:
    stateRetentionPolicy:
      anyTerminal: "1h"
`
	tombstoneAfter = `
apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: wftombstone
spec:
  workflow:
    stateRetentionPolicy:
      anyTerminal: "1s"
`
)

// tombstone: a run that tamper detection fails is completed by the tamper
// marker, whose save records the retention decision like any other terminal
// save, so a re-settle after a SIGHUP reload keeps the deadline.
type tombstone struct {
	workflow   *workflow.Workflow
	configFile string
	log        *log.Log
}

func (s *tombstone) Setup(t *testing.T) []framework.Option {
	s.configFile = os.WriteFileYaml(t, tombstoneBefore)
	s.log = log.New()
	s.workflow = workflow.New(t,
		workflow.WithHistorySigning(t),
		workflow.WithDaprdOptions(0,
			daprd.WithConfigs(s.configFile),
			daprd.WithExecOptions(exec.WithStdout(s.log), exec.WithStderr(s.log)),
		),
	)
	return []framework.Option{framework.WithProcesses(s.workflow)}
}

func (s *tombstone) Run(t *testing.T, ctx context.Context) {
	s.workflow.WaitUntilRunning(t, ctx)

	require.NoError(t, s.workflow.Registry().AddWorkflowN("waits", func(ctx *task.WorkflowContext) (any, error) {
		return nil, ctx.WaitForSingleEvent("go", time.Minute).Await(nil)
	}))
	cl := s.workflow.BackendClient(t, ctx)
	rows := fworkflow.InstanceRowCounter(t, ctx, s.workflow)
	sched := fworkflow.SchedulerClient(t, ctx, s.workflow)

	id, err := cl.ScheduleNewWorkflow(ctx, "waits", api.WithInstanceID("stable-tombstone"))
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowStart(ctx, id)
	require.NoError(t, err)

	// Break the signature chain of the running instance, and drop the cached
	// state so the next load verifies it.
	histKey, raw := s.workflow.DB().FirstStateValue(t, ctx, string(id), "history")
	var evt protos.HistoryEvent
	require.NoError(t, proto.Unmarshal(raw, &evt))
	evt.EventId += 9999
	updated, err := proto.Marshal(&evt)
	require.NoError(t, err)
	s.workflow.DB().WriteStateValue(t, ctx, histKey, updated)
	s.workflow.Dapr().Restart(t, ctx)
	s.workflow.WaitUntilRunning(t, ctx)
	cl = s.workflow.BackendClient(t, ctx)

	require.NoError(t, cl.RaiseEvent(ctx, id, "go"))
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		meta, merr := cl.FetchWorkflowMetadata(ctx, id)
		if !assert.NoError(c, merr) {
			return
		}
		assert.Equal(c, protos.OrchestrationStatus_ORCHESTRATION_STATUS_FAILED, meta.GetRuntimeStatus())
		assert.Equal(c, wferrors.ErrorTypeHistoryTampered, meta.GetFailureDetails().GetErrorType())
	}, time.Second*20, time.Millisecond*10)

	// The tombstone deletes the instance's reminders, so nothing settles it
	// until something fires at it.
	fworkflow.Resettle(t, ctx, s.workflow, sched, string(id))
	var due string
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		due = fworkflow.RetentionDueTime(c, ctx, s.workflow, sched, string(id))
		assert.NotEmpty(c, due)
	}, time.Second*10, time.Millisecond*10)

	os.WriteFileTo(t, s.configFile, tombstoneAfter)
	s.log.Reset()
	s.workflow.Dapr().SignalHUP(t)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, s.log.Contains("dapr initialized. Status: Running"))
	}, time.Second*20, time.Millisecond*10)
	s.workflow.WaitUntilRunning(t, ctx)

	fworkflow.Resettle(t, ctx, s.workflow, sched, string(id))
	// A deadline moved to the reloaded 1s TTL is already past: wait longer
	// than it would take to fire before checking nothing was purged.
	time.Sleep(time.Second * 3)
	assert.Equal(t, due, fworkflow.RetentionDueTime(t, ctx, s.workflow, sched, string(id)), "the re-settle moved the tombstoned run's deadline")
	assert.Positive(t, rows(t, string(id)), "a tombstoned run was purged by a TTL reloaded after it failed")
}
