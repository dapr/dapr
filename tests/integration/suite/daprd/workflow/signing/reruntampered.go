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

package signing

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/state/errors"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	dworkflow "github.com/dapr/durabletask-go/workflow"
)

func init() {
	suite.Register(new(reruntampered))
}

// reruntampered verifies that a workflow which was terminally failed by
// tamper detection cannot be used as the source of a rerun. The tombstoned
// instance is loaded with signature verification bypassed, so forking its
// history would re-sign the untrusted events into a new instance.
type reruntampered struct {
	workflow *workflow.Workflow
}

func (r *reruntampered) Setup(t *testing.T) []framework.Option {
	r.workflow = workflow.New(t, workflow.WithHistorySigning(t))

	return []framework.Option{
		framework.WithProcesses(r.workflow),
	}
}

func (r *reruntampered) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	reg := dworkflow.NewRegistry()
	require.NoError(t, reg.AddWorkflowN("sign-rerun-tampered", func(ctx *dworkflow.WorkflowContext) (any, error) {
		if err := ctx.CallActivity("noop").Await(nil); err != nil {
			return nil, err
		}
		var payload string
		if err := ctx.WaitForExternalEvent("continue", time.Second*30).Await(&payload); err != nil {
			return nil, err
		}
		return payload, nil
	}))
	require.NoError(t, reg.AddActivityN("noop", func(dworkflow.ActivityContext) (any, error) {
		return nil, nil
	}))

	client := r.workflow.WorkflowClient(t, ctx)
	require.NoError(t, client.StartWorker(ctx, reg))

	id, err := client.ScheduleWorkflow(ctx, "sign-rerun-tampered")
	require.NoError(t, err)
	meta, err := client.WaitForWorkflowStart(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, dworkflow.StatusRunning, meta.RuntimeStatus)

	// Tamper a history event so the signature chain no longer verifies.
	histKey, raw := r.workflow.DB().FirstStateValue(t, ctx, id, "history")
	var evt protos.HistoryEvent
	require.NoError(t, proto.Unmarshal(raw, &evt))
	evt.EventId += 9999
	updated, err := proto.Marshal(&evt)
	require.NoError(t, err)
	r.workflow.DB().WriteStateValue(t, ctx, histKey, updated)

	// Restart to drop the cached (untampered) state.
	r.workflow.Dapr().Restart(t, ctx)
	r.workflow.WaitUntilRunning(t, ctx)

	client = r.workflow.WorkflowClient(t, ctx)
	require.NoError(t, client.StartWorker(ctx, reg))
	d := r.workflow.Dapr()
	d.WaitUntilActorTypeHosted(t, ctx, "dapr.internal."+d.Namespace()+"."+d.AppID()+".workflow")

	// Activate the orchestrator actor so the load detects the tampered
	// history and tombstones the workflow.
	require.NoError(t, client.RaiseEvent(ctx, id, "continue", dworkflow.WithEventPayload("real-event")))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		meta, merr := client.FetchWorkflowMetadata(ctx, id)
		if !assert.NoError(c, merr) || !assert.NotNil(c, meta) {
			return
		}
		assert.Equal(c, dworkflow.StatusFailed, meta.RuntimeStatus)
		assert.Equal(c, wferrors.ErrorTypeHistoryTampered, meta.FailureDetails.GetErrorType())
	}, time.Second*10, time.Millisecond*10)

	// The tombstoned instance is terminal, but its history is untrusted and
	// must not be forked into a new, signed instance.
	_, err = client.RerunWorkflowFromEvent(ctx, id, 0, dworkflow.WithRerunNewInstanceID("rerun"))
	assert.Equal(t, status.Error(codes.FailedPrecondition, "'"+id+"': cannot rerun a workflow that failed history tamper detection"), err)

	_, err = client.FetchWorkflowMetadata(ctx, "rerun")
	require.ErrorIs(t, err, api.ErrInstanceNotFound)
}
