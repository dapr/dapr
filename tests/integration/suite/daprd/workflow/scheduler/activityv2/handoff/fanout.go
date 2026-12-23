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

package handoff

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	wf "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(fanout))
}

// fanout has one workflow hold several activities in flight while daprds of
// the same app join. The halt for the placement change collects the in-flight
// claims of all moved activity actors in one pass: a moved activity must still
// get its claim guard, every body must run once and the workflow must finish.
type fanout struct {
	workflow *workflow.Workflow
	joiners  [2]*daprd.Daprd
	// churners join one at a time, each after another fan-out, only when a
	// churn round moved no in-flight actor.
	churners [2]*daprd.Daprd
}

func (f *fanout) Setup(t *testing.T) []framework.Option {
	fp := []daprd.Option{
		daprd.WithFeatureEnabled(t, "WorkflowsFastPath"),
		daprd.WithWorkflowJanitorPeriod(t, time.Second),
	}
	f.workflow = workflow.New(t, workflow.WithDaprdOptions(0, fp...))

	// Deliberately not in WithProcesses: Run starts them at the churn moment.
	newDaprd := func() *daprd.Daprd {
		dopts := []daprd.Option{
			daprd.WithAppID(f.workflow.Dapr().AppID()),
			daprd.WithResourceFiles(f.workflow.DB().GetComponent(t)),
			daprd.WithSchedulerAddresses(f.workflow.Scheduler().Address()),
		}
		if f.workflow.HasPlacement() {
			dopts = append(dopts, daprd.WithPlacementAddresses(f.workflow.Placement().Address()))
		}
		return daprd.New(t, append(dopts, append(fp, f.workflow.JoinOptions(t)...)...)...)
	}
	for i := range f.joiners {
		f.joiners[i] = newDaprd()
	}
	for i := range f.churners {
		f.churners[i] = newDaprd()
	}

	return []framework.Option{
		framework.WithProcesses(f.workflow),
	}
}

func (f *fanout) Run(t *testing.T, ctx context.Context) {
	f.workflow.WaitUntilRunning(t, ctx)

	const width = 8

	var executions atomic.Int64
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	wfFn := func(c *task.WorkflowContext) (any, error) {
		tasks := make([]task.Task, width)
		for i := range tasks {
			tasks[i] = c.CallActivity("Slow", task.WithActivityInput(i))
		}
		for _, tsk := range tasks {
			if err := tsk.Await(nil); err != nil {
				return nil, err
			}
		}
		return "done", nil
	}
	actFn := func(c task.ActivityContext) (any, error) {
		executions.Add(1)
		select {
		case <-release:
			return nil, nil
		case <-c.Context().Done():
			return nil, c.Context().Err()
		}
	}

	require.NoError(t, f.workflow.Registry().AddWorkflowN("Fanout", wfFn))
	require.NoError(t, f.workflow.Registry().AddActivityN("Slow", actFn))
	client := f.workflow.BackendClient(t, ctx)

	var ids []string
	start := func() {
		t.Helper()
		resp, err := f.workflow.GRPCClient(t, ctx).StartWorkflowBeta1(ctx, &rtv1.StartWorkflowRequest{
			WorkflowComponent: "dapr",
			WorkflowName:      "Fanout",
		})
		require.NoError(t, err)
		ids = append(ids, resp.GetInstanceId())
		require.Eventually(t, func() bool {
			return executions.Load() >= int64(len(ids)*width)
		}, time.Second*30, time.Millisecond*10,
			"every scheduled activity body must be mid-execution before the churn")
	}
	start()

	join := func(d *daprd.Daprd) {
		t.Helper()
		registry := task.NewTaskRegistry()
		require.NoError(t, registry.AddWorkflowN("Fanout", wfFn))
		require.NoError(t, registry.AddActivityN("Slow", actFn))
		f.workflow.Join(t, ctx, d, registry)
	}
	for _, joiner := range f.joiners {
		join(joiner)
	}

	// A claim record shows a moved in-flight activity got its guard. Every
	// actor can stay put in a round, so each rescue round fans out again and
	// churns once more.
	extends := make([]func(), 0, len(f.churners))
	for _, churner := range f.churners {
		extends = append(extends, func() {
			start()
			join(churner)
		})
	}
	wf.EnsureClaimRecords(t, ctx, f.workflow.DB(), extends)

	close(release)

	for _, id := range ids {
		metadata, err := client.WaitForWorkflowCompletion(ctx, api.InstanceID(id))
		require.NoError(t, err)
		assert.Equal(t, "ORCHESTRATION_STATUS_COMPLETED", metadata.GetRuntimeStatus().String())
	}

	assert.Equal(t, int64(len(ids)*width), executions.Load(),
		"every activity body must run exactly once even when daprds join mid-execution")
}
