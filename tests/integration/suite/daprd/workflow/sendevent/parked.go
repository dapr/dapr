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

package sendevent

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

// parked is a workflow instance of another app whose app is stopped after
// the instance was created. An event sent to it while the app is down stays
// owed, and the instance exists before the app can be reached again, so the
// delivery is never refused as sent to a missing instance.
type parked struct {
	wf       *workflow.Workflow
	appID    string
	id       string
	registry *task.TaskRegistry
}

// newParked creates instance id of a workflow that returns the input of the
// first "ping" event, on a daprd of appID, then stops that daprd.
func newParked(t *testing.T, ctx context.Context, wf *workflow.Workflow, appID, id string) *parked {
	t.Helper()
	p := &parked{wf: wf, appID: appID, id: id, registry: task.NewTaskRegistry()}
	require.NoError(t, p.registry.AddWorkflowN("ping-target", func(ctx *task.WorkflowContext) (any, error) {
		var in string
		if werr := ctx.WaitForSingleEvent("ping", time.Hour).Await(&in); werr != nil {
			return nil, werr
		}
		return in, nil
	}))

	d := wf.NewDaprd(t, daprd.WithAppID(appID))
	wf.Join(t, ctx, d, p.registry)
	cl := client.NewTaskHubGrpcClient(d.GRPCConn(t, ctx), logger.New(t))
	_, err := cl.ScheduleNewWorkflow(ctx, "ping-target", api.WithInstanceID(api.InstanceID(id)))
	require.NoError(t, err)
	_, err = cl.WaitForWorkflowStart(ctx, api.InstanceID(id))
	require.NoError(t, err)

	version := wf.PlacementVersion(t, ctx)
	d.Cleanup(t)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Greater(c, wf.PlacementVersion(t, ctx), version, "the stopped daprd must leave placement")
	}, 15*time.Second, 10*time.Millisecond)
	return p
}

// resume starts the app again and returns the instance's output once it
// completes.
func (p *parked) resume(t *testing.T, ctx context.Context) string {
	t.Helper()
	d := p.wf.NewDaprd(t, daprd.WithAppID(p.appID))
	p.wf.Join(t, ctx, d, p.registry)
	cl := client.NewTaskHubGrpcClient(d.GRPCConn(t, ctx), logger.New(t))
	meta, err := cl.WaitForWorkflowCompletion(ctx, api.InstanceID(p.id))
	require.NoError(t, err)
	return meta.GetOutput().GetValue()
}
