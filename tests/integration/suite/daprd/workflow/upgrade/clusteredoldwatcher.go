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

package upgrade

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/binary"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(clusteredOldWatcher))
}

// clusteredOldWatcher runs a release daprd as the one that dispatches
// activities and waits for their results, and this build as the one their
// executor keys move to. The release daprd waits on the watch stream
// (DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK), which follows a key that moves
// to another daprd. It announces no acknowledgements, and this build's
// executor actors must serve it as before: every workflow completes.
type clusteredOldWatcher struct {
	workflow *workflow.Workflow
	legacy   string
	appID    string
}

func (m *clusteredOldWatcher) Setup(t *testing.T) []framework.Option {
	m.legacy = binary.EnvValue("daprd_legacy")
	if m.legacy == "" {
		t.Skip("DAPR_INTEGRATION_DAPRD_LEGACY_PATH not set")
	}
	if workflow.FastPathFromEnv() || workflow.SigningFromEnv() || workflow.SchedulerPlacementFromEnv() {
		t.Skip("mixed-version tests run in the default workflow mode only")
	}

	m.appID = uuid.NewString()
	m.workflow = workflow.New(
		t,
		workflow.WithDaprds(1),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(
			0,
			daprd.WithAppID(m.appID),
			daprd.WithExecPath(m.legacy),
			daprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_FORCE_WATCH_FALLBACK", "1000000")),
		),
	)

	return []framework.Option{
		framework.WithProcesses(m.workflow),
	}
}

func (m *clusteredOldWatcher) Run(t *testing.T, ctx context.Context) {
	m.workflow.WaitUntilRunning(t, ctx)

	const instances = 24

	release := make(chan struct{})
	var released atomic.Bool
	t.Cleanup(func() {
		if released.CompareAndSwap(false, true) {
			close(release)
		}
	})
	var started atomic.Int32
	register := func(reg *task.TaskRegistry) {
		require.NoError(t, reg.AddWorkflowN("mixed", func(ctx *task.WorkflowContext) (any, error) {
			var out string
			err := ctx.CallActivity("hold").Await(&out)
			return out, err
		}))
		require.NoError(t, reg.AddActivityN("hold", func(task.ActivityContext) (any, error) {
			started.Add(1)
			<-release
			return "done", nil
		}))
	}
	register(m.workflow.RegistryN(0))

	cl := client.NewTaskHubGrpcClient(m.workflow.DaprN(0).GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, m.workflow.RegistryN(0)))
	m.workflow.WaitForConnectedWorkersN(t, ctx, 0, 1)

	ids := make([]api.InstanceID, instances)
	for i := range ids {
		ids[i] = api.InstanceID(fmt.Sprintf("mixed-%d", i))
		_, err := cl.ScheduleNewWorkflow(ctx, "mixed", api.WithInstanceID(ids[i]))
		require.NoError(t, err)
	}
	activityType := m.workflow.ActivityActorType(0)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, int32(instances), started.Load())
		n, _ := m.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Equal(c, instances, n)
	}, time.Second*15, time.Millisecond*10)

	// A daprd of the other build joins and takes about half of the keys.
	// Their results park on its executor actors, and daprd 0 watches them
	// there.
	joinedReg := task.NewTaskRegistry()
	register(joinedReg)
	joined := m.workflow.NewDaprd(t, daprd.WithAppID(m.appID))
	m.workflow.Join(t, ctx, joined, joinedReg)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		n, _ := m.workflow.DaprN(0).ActiveActorCount(c, ctx, activityType)
		assert.Less(c, n, instances, "no running activity's key moved off daprd 0")
	}, time.Second*10, time.Millisecond*10)

	released.Store(true)
	close(release)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var stalled []string
		for _, id := range ids {
			meta, err := cl.FetchWorkflowMetadata(ctx, id)
			if !assert.NoError(c, err) {
				return
			}
			if !api.WorkflowMetadataIsComplete(meta) {
				stalled = append(stalled, string(id))
			}
		}
		assert.Empty(c, stalled, "workflows stalled with daprds of two builds")
	}, time.Second*30, time.Millisecond*250)

	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		assert.JSONEq(t, `"done"`, meta.GetOutput().GetValue(), id)
	}
}
