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
package actors

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api/protos"
)

// newUnreachableExecutorBackend returns a backend whose executor keys are all
// on another daprd that cannot be reached: every call to it fails, and every
// watch stream fails, or with block set, stays open without serving anything.
func newUnreachableExecutorBackend(t *testing.T, block bool) *ClusterTasksBackend {
	t.Helper()

	unreachable := errors.New("executor actor's daprd is unreachable")
	routerFake := routerfake.New().
		WithCallFn(func(context.Context, *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			return nil, unreachable
		}).
		WithCallStreamFn(func(ctx context.Context, _ *internalsv1pb.InternalInvokeRequest, _ func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
			if block {
				<-ctx.Done()
				return ctx.Err()
			}
			return unreachable
		})
	be, err := NewClusterTasksBackend(ClusterTasksBackendOptions{
		Actors: actorsfake.New().
			WithRouter(func(context.Context) (router.Interface, error) {
				return routerFake, nil
			}).
			WithPlacementLookupActor(func(context.Context, *actorsapi.LookupActorRequest) (*actorsapi.LookupActorResponse, error) {
				return &actorsapi.LookupActorResponse{Local: false}, nil
			}),
		ExecutorActorType: moveTestExecutorType,
		Pending:           pending.New(),
	})
	require.NoError(t, err)
	return be
}

// Test_activityWaitOnRemoteKeyKeepsRegistration: an activity is dispatched
// while its executor key is on another daprd, and watching it there fails.
// The wait must not fail, and the result its worker reports to this daprd
// must reach it.
func Test_activityWaitOnRemoteKeyKeepsRegistration(t *testing.T) {
	t.Parallel()
	be := newUnreachableExecutorBackend(t, false)

	type result struct {
		res *protos.ActivityResponse
		err error
	}
	got := make(chan result, 4)
	dereg := be.OnActivityCompletion(&protos.ActivityRequest{
		WorkflowInstance: &protos.WorkflowInstance{InstanceId: "wf"},
		TaskId:           0,
	}, func(res *protos.ActivityResponse, err error) {
		got <- result{res: res, err: err}
	})
	t.Cleanup(dereg)

	select {
	case r := <-got:
		require.Fail(t, "the wait was settled before the result came", "error: %v", r.err)
	case <-time.After(500 * time.Millisecond):
	}

	require.NoError(t, be.CompleteActivityTask(t.Context(), &protos.ActivityResponse{
		InstanceId: "wf",
		TaskId:     0,
		Result:     wrapperspb.String("done"),
	}))
	select {
	case r := <-got:
		require.NoError(t, r.err)
		assert.Equal(t, "done", r.res.GetResult().GetValue())
	case <-time.After(5 * time.Second):
		require.Fail(t, "the result did not reach the wait")
	}
}

// Test_workflowWaitOnRemoteKeyKeepsRegistration: a workflow turn is
// dispatched while its executor key is on another daprd that cannot be
// called. The result its worker reports to this daprd must reach it.
func Test_workflowWaitOnRemoteKeyKeepsRegistration(t *testing.T) {
	t.Parallel()
	be := newUnreachableExecutorBackend(t, true)

	type result struct {
		res *protos.WorkflowResponse
		err error
	}
	got := make(chan result, 4)
	dereg := be.OnWorkflowTaskCompletion(&protos.WorkflowRequest{InstanceId: "wf"}, func(res *protos.WorkflowResponse, err error) {
		got <- result{res: res, err: err}
	})
	t.Cleanup(dereg)

	require.NoError(t, be.CompleteWorkflowTask(t.Context(), &protos.WorkflowResponse{InstanceId: "wf"}))
	select {
	case r := <-got:
		require.NoError(t, r.err)
		assert.Equal(t, "wf", r.res.GetInstanceId())
	case <-time.After(5 * time.Second):
		require.Fail(t, "the result did not reach the wait")
	}
}
