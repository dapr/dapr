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
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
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
	suite.Register(new(rerunnotrefused))
}

// rerunnotrefused fails the wait of activity dispatches whose worker still
// runs, under pull dispatch on two daprds, each with a worker that sends no
// completion token and whose reports go to the other daprd. Each activity's
// row gets a refusal with no token, as the key's owner records for a result
// with no token that reached it while no dispatch's stream was attached, and
// a report of another dispatch has each dispatch whose key's owner is the
// other daprd read its row: those dispatches' waits fail, and their
// activities run again after a backoff. Each such dispatch's worker reports
// as soon as its wait fails, before its rerun's nudge stream is open: the
// owner has no stream to give the result to. That result is not the rerun's
// to refuse, as its worker has not run: the rerun holds its work item until
// its stream is open and its row read, and takes its own worker's result.
// No activity runs more than twice, and every workflow completes.
type rerunnotrefused struct {
	workflow *workflow.Workflow
}

func (r *rerunnotrefused) Setup(t *testing.T) []framework.Option {
	appID := uuid.NewString()
	config := daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: pulldispatch
spec:
  workflow:
    maxConcurrentActivityInvocations: 32
    activityDispatchMode: pull
`)
	r.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithFastPath(false),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID), config),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID), config),
	)
	return []framework.Option{framework.WithProcesses(r.workflow)}
}

func (r *rerunnotrefused) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	// Enough that the key's owner is the other daprd for some dispatches:
	// about half of them.
	const instances = 24
	ids := make([]api.InstanceID, instances)
	runs := make(map[api.InstanceID]*atomic.Int32, instances)
	release := make(map[api.InstanceID]chan struct{}, instances)
	for i := range ids {
		ids[i] = api.InstanceID(uuid.NewString())
		runs[ids[i]] = new(atomic.Int32)
		release[ids[i]] = make(chan struct{})
	}
	var releaseLock sync.Mutex
	released := make(map[api.InstanceID]bool, instances)
	releaseOne := func(id api.InstanceID) {
		releaseLock.Lock()
		defer releaseLock.Unlock()
		if !released[id] {
			released[id] = true
			close(release[id])
		}
	}
	t.Cleanup(func() {
		for _, id := range ids {
			releaseOne(id)
		}
	})

	for i := range 2 {
		reg := r.workflow.RegistryN(i)
		require.NoError(t, reg.AddWorkflowN("rerun", func(ctx *task.WorkflowContext) (any, error) {
			var run int32
			err := ctx.CallActivity("work", task.WithActivityInput(string(ctx.ID))).Await(&run)
			return run, err
		}))
		// The first run of each activity waits until the test lets it go;
		// a run again takes a second.
		require.NoError(t, reg.AddActivityN("work", func(actx task.ActivityContext) (any, error) {
			var id api.InstanceID
			if err := actx.GetInput(&id); err != nil {
				return nil, err
			}
			run := runs[id].Add(1)
			if run == 1 {
				select {
				case <-release[id]:
				case <-actx.Context().Done():
					return nil, actx.Context().Err()
				}
				return run, nil
			}
			select {
			case <-time.After(time.Second):
			case <-actx.Context().Done():
				return nil, actx.Context().Err()
			}
			return run, nil
		}))
	}

	for i := range 2 {
		route := &workflow.RouteComplete{
			ClientConnInterface: r.workflow.DaprN(i).GRPCConn(t, ctx),
			Other:               r.workflow.DaprN(1-i).GRPCConn(t, ctx),
			DropToken:           true,
		}
		require.NoError(t, client.NewTaskHubGrpcClient(route, logger.New(t)).StartWorkItemListener(ctx, r.workflow.RegistryN(i)))
		r.workflow.WaitForExactlyConnectedWorkersN(t, ctx, i, 1)
	}

	cl := client.NewTaskHubGrpcClient(r.workflow.DaprN(0).GRPCConn(t, ctx), logger.New(t))
	for _, id := range ids {
		_, err := cl.ScheduleNewWorkflow(ctx, "rerun", api.WithInstanceID(id))
		require.NoError(t, err)
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range ids {
			assert.Positive(c, runs[id].Load(), id)
		}
	}, 20*time.Second, 10*time.Millisecond)

	refusedAt := time.UnixMilli(time.Now().UnixMilli())
	sidecar := protos.NewTaskHubSidecarServiceClient(r.workflow.DaprN(0).GRPCConn(t, ctx))
	for _, id := range ids {
		r.workflow.WriteReportRow(t, ctx, id, report.Row{Refusals: []report.Refusal{{At: refusedAt}}})
		_, err := sidecar.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId:      string(id),
			TaskId:          0,
			CompletionToken: "another-dispatch",
		})
		require.NoError(t, err)
	}

	// A dispatch whose wait failed removed the refusal from its row: its
	// worker reports now. A dispatch whose key is on its own daprd does not
	// read its row, and its worker reports once the others have.
	refused := make(map[api.InstanceID]bool, instances)
	for last := time.Now(); len(refused) < instances && time.Since(last) < 5*time.Second; time.Sleep(5 * time.Millisecond) {
		for _, id := range ids {
			if refused[id] {
				continue
			}
			row := r.workflow.ReadReportRow(t, ctx, id)
			if row != nil && !slices.ContainsFunc(row.Refusals, func(r report.Refusal) bool { return r.Token == "" && r.At.Equal(refusedAt) }) {
				refused[id] = true
				releaseOne(id)
				last = time.Now()
			}
		}
	}
	require.NotEmpty(t, refused, "no dispatch's wait failed: no key's owner was the other daprd")
	for _, id := range ids {
		releaseOne(id)
	}

	wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var eg errgroup.Group
	for _, id := range ids {
		eg.Go(func() error {
			_, err := cl.WaitForWorkflowCompletion(wctx, id)
			return err
		})
	}
	require.NoError(t, eg.Wait())
	for _, id := range ids {
		meta, err := cl.FetchWorkflowMetadata(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, api.RUNTIME_STATUS_COMPLETED, meta.GetRuntimeStatus(), id)
		if refused[id] {
			assert.Equal(t, int32(2), runs[id].Load(), "the activity of %s, whose wait failed, did not run exactly twice: its rerun was refused", id)
		} else {
			assert.Equal(t, int32(1), runs[id].Load(), "the activity of %s ran again", id)
		}
	}
}
