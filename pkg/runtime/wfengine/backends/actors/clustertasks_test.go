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
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	"github.com/dapr/dapr/pkg/actors/targets"
	targetserrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
)

// newClusterTasksTestBackend wires a ClusterTasksBackend to a real executor
// actor factory through fakes: the router invokes executor actors in-process
// and placement always resolves the executor actor locally, mirroring the
// co-located steady state under WorkflowsClusteredDeployment.
func newClusterTasksTestBackend(t *testing.T) *ClusterTasksBackend {
	be, _ := newClusterTasksTestBackendPlaced(t, true)
	return be
}

// newClusterTasksTestBackendPlaced is newClusterTasksTestBackend with control
// over whether placement resolves the executor actor locally; local=false
// exercises the watch-stream fallback. It also returns the executor actor
// factory, so a test can observe executor actor deactivation.
func newClusterTasksTestBackendPlaced(t *testing.T, local bool) (*ClusterTasksBackend, targets.Factory) {
	t.Helper()

	const executorType = "dapr.internal.default.test.executor"
	p := pending.New()

	// Like the real router, retry a call that landed on an executor actor
	// closing after an empty claim: the close removes it from the table, so
	// the retry reaches a fresh actor.
	var execFactory targets.Factory
	routerFake := routerfake.New().
		WithCallFn(func(ctx context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			for {
				res, err := execFactory.GetOrCreate(req.GetActor().GetActorId()).InvokeMethod(ctx, req)
				if !targetserrors.IsClosed(err) || ctx.Err() != nil {
					return res, err
				}
			}
		}).
		WithCallStreamFn(func(ctx context.Context, req *internalsv1pb.InternalInvokeRequest, stream func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
			for {
				err := execFactory.GetOrCreate(req.GetActor().GetActorId()).InvokeStream(ctx, req, stream)
				if !targetserrors.IsClosed(err) || ctx.Err() != nil {
					return err
				}
			}
		})
	actorsFake := actorsfake.New().
		WithRouter(func(context.Context) (router.Interface, error) {
			return routerFake, nil
		}).
		WithPlacementLookupActor(func(context.Context, *actorsapi.LookupActorRequest) (*actorsapi.LookupActorResponse, error) {
			return &actorsapi.LookupActorResponse{Local: local}, nil
		})

	var err error
	execFactory, err = executor.New(t.Context(), executor.Options{
		Actors:    actorsFake,
		ActorType: executorType,
		Pending:   p,
		// A report that no waiter takes is answered after this.
		ParkTimeout: time.Second,
	})
	require.NoError(t, err)

	be, err := NewClusterTasksBackend(ClusterTasksBackendOptions{
		Actors:            actorsFake,
		ExecutorActorType: executorType,
		Pending:           p,
	})
	require.NoError(t, err)
	return be, execFactory
}

// Test_onCompletion covers the event-driven registration path behind
// backend.CompletionCallbackBackend: the callback runs on the goroutine that
// delivers the completion, registration is eager, and stale parked
// completions are claimed at registration time.
func Test_onCompletion(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second*10)
	t.Cleanup(cancel)

	t.Run("activity completion runs the callback on the completing goroutine", func(t *testing.T) {
		t.Parallel()
		be := newClusterTasksTestBackend(t)

		var resp *protos.ActivityResponse
		var cbErr error
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a1"},
			TaskId:           0,
		}, func(r *protos.ActivityResponse, err error) {
			resp, cbErr = r, err
		})
		t.Cleanup(dereg)

		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId: "a1",
			TaskId:     0,
			Result:     wrapperspb.String("ok"),
		}))

		// No synchronization: the callback must have run before
		// CompleteActivityTask returned, on this goroutine.
		require.NoError(t, cbErr)
		require.NotNil(t, resp)
		assert.Equal(t, "ok", resp.GetResult().GetValue())
		assert.Equal(t, 1, be.pending.Len(), "the registration must stay armed until deregistered")
	})

	t.Run("workflow completion runs the callback on the completing goroutine", func(t *testing.T) {
		t.Parallel()
		be := newClusterTasksTestBackend(t)

		var resp *protos.WorkflowResponse
		var cbErr error
		dereg := be.OnWorkflowTaskCompletion(&protos.WorkflowRequest{
			InstanceId: "w1",
		}, func(r *protos.WorkflowResponse, err error) {
			resp, cbErr = r, err
		})
		t.Cleanup(dereg)

		require.NoError(t, be.CompleteWorkflowTask(ctx, &protos.WorkflowResponse{
			InstanceId: "w1",
		}))

		require.NoError(t, cbErr)
		require.NotNil(t, resp)
		assert.Equal(t, "w1", resp.GetInstanceId())
	})

	t.Run("stale parked completion is claimed at registration", func(t *testing.T) {
		t.Parallel()
		be, execFactory := newClusterTasksTestBackendPlaced(t, true)

		// No waiter registered: the completion parks on the co-located
		// executor actor, as a stale completion of a superseded attempt does.
		// Its report is answered once a waiter takes it.
		staleDone := reportAsync(ctx, be, &protos.ActivityResponse{
			InstanceId: "a2",
			TaskId:     0,
			Result:     wrapperspb.String("stale"),
		})
		require.Eventually(t, func() bool { return execFactory.Exists(common.ActivityActorID("a2", 0)) },
			5*time.Second, 10*time.Millisecond)

		var resp *protos.ActivityResponse
		var cbErr error
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a2"},
			TaskId:           0,
		}, func(r *protos.ActivityResponse, err error) {
			resp, cbErr = r, err
		})
		t.Cleanup(dereg)

		require.NoError(t, <-staleDone)
		require.NoError(t, cbErr)
		require.NotNil(t, resp, "registration must drain the parked completion")
		assert.Equal(t, "stale", resp.GetResult().GetValue())
		// The drained payload may be a superseded attempt's that durabletask
		// discards by token: the registration must stay armed for the
		// genuine completion, and only deregistration removes it.
		assert.Equal(t, 1, be.pending.Len(), "the registration must survive the parked-claim drain")
		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId: "a2",
			TaskId:     0,
			Result:     wrapperspb.String("genuine"),
		}))
		assert.Equal(t, "genuine", resp.GetResult().GetValue(),
			"a delivery after the stale drain must still reach the callback")
		dereg()
		assert.Equal(t, 0, be.pending.Len())
	})

	t.Run("cancellation surfaces ErrTaskCancelled", func(t *testing.T) {
		t.Parallel()
		be := newClusterTasksTestBackend(t)

		var cbErr error
		fired := false
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a3"},
			TaskId:           0,
		}, func(_ *protos.ActivityResponse, err error) {
			fired, cbErr = true, err
		})
		t.Cleanup(dereg)

		require.NoError(t, be.CancelActivityTask(ctx, "a3", 0))
		require.True(t, fired)
		require.ErrorIs(t, cbErr, api.ErrTaskCancelled)
	})

	// The cancellation of a wait that has ended, such as one the disconnect
	// sweep took before the wait settled, must not be recorded on the
	// executor actor, where a later attempt of the task would get it.
	t.Run("a cancellation that finds no wait does not reach a later one", func(t *testing.T) {
		t.Parallel()
		be := newClusterTasksTestBackend(t)

		require.NoError(t, be.CancelActivityTask(ctx, "a4", 0))

		fired := false
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a4"},
			TaskId:           0,
		}, func(*protos.ActivityResponse, error) {
			fired = true
		})
		t.Cleanup(dereg)

		assert.False(t, fired, "a later wait got the cancellation of one that had ended")
	})

	t.Run("a wait on the watch stream alone is cancelled at the executor actor", func(t *testing.T) {
		t.Parallel()
		be := newClusterTasksTestBackend(t)

		untrack := be.trackWatchOnly(executor.PendingKey(executor.TaskTypeActivity, common.ActivityActorID("a5", 0)))
		require.NoError(t, be.CancelActivityTask(ctx, "a5", 0))
		untrack()

		var cbErr error
		fired := false
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a5"},
			TaskId:           0,
		}, func(_ *protos.ActivityResponse, err error) {
			fired, cbErr = true, err
		})
		t.Cleanup(dereg)

		require.True(t, fired)
		require.ErrorIs(t, cbErr, api.ErrTaskCancelled)
	})

	t.Run("deregister prevents delivery", func(t *testing.T) {
		t.Parallel()
		be := newClusterTasksTestBackend(t)

		fired := false
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a5"},
			TaskId:           0,
		}, func(*protos.ActivityResponse, error) {
			fired = true
		})
		dereg()

		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId: "a5",
			TaskId:     0,
		}))
		assert.False(t, fired, "deregistered callback must never fire")
		dereg()
	})

	t.Run("non-local placement keeps the registration and watches", func(t *testing.T) {
		t.Parallel()
		be, _ := newClusterTasksTestBackendPlaced(t, false)

		respCh := make(chan *protos.WorkflowResponse, 1)
		errCh := make(chan error, 1)
		dereg := be.OnWorkflowTaskCompletion(&protos.WorkflowRequest{
			InstanceId: "w2",
		}, func(r *protos.WorkflowResponse, err error) {
			respCh <- r
			errCh <- err
		})
		t.Cleanup(dereg)

		assert.Equal(t, 1, be.pending.Len(), "a result reported to this daprd must be delivered here")

		require.NoError(t, be.CompleteWorkflowTask(ctx, &protos.WorkflowResponse{
			InstanceId: "w2",
		}))

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-ctx.Done():
			require.Fail(t, "timed out waiting for the delivery")
		}
		assert.Equal(t, "w2", (<-respCh).GetInstanceId())
	})

	t.Run("watch fallback keeps watching after a stale delivery", func(t *testing.T) {
		t.Parallel()
		be, execFactory := newClusterTasksTestBackendPlaced(t, false)

		// A superseded attempt's completion is parked on the executor actor
		// before the new attempt registers, so the watch stream serves it
		// first. Its report is answered once the watcher took it.
		staleDone := reportAsync(ctx, be, &protos.ActivityResponse{
			InstanceId: "a6",
			TaskId:     0,
			Result:     wrapperspb.String("stale"),
		})
		require.Eventually(t, func() bool { return execFactory.Exists(common.ActivityActorID("a6", 0)) },
			5*time.Second, 10*time.Millisecond)

		respCh := make(chan *protos.ActivityResponse, 2)
		errCh := make(chan error, 2)
		proceed := make(chan struct{})
		// Release the callback even if an assertion below fails first.
		closeProceed := sync.OnceFunc(func() { close(proceed) })
		t.Cleanup(closeProceed)
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a6"},
			TaskId:           0,
		}, func(r *protos.ActivityResponse, err error) {
			respCh <- r
			errCh <- err
			<-proceed
		})
		t.Cleanup(dereg)

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-ctx.Done():
			require.Fail(t, "timed out waiting for the stale delivery")
		}
		assert.Equal(t, "stale", (<-respCh).GetResult().GetValue())
		require.NoError(t, <-staleDone)

		// The stream that served the stale completion deactivates its
		// executor actor. Let the deactivation finish before the callback
		// returns, so the next watch lands on a fresh actor.
		actorID := common.ActivityActorID("a6", 0)
		assert.Eventually(t, func() bool {
			return !execFactory.Exists(actorID)
		}, 5*time.Second, 10*time.Millisecond)

		// durabletask discards the stale delivery by its completion token and
		// keeps the registration armed: the genuine completion must still
		// reach the callback.
		closeProceed()
		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId: "a6",
			TaskId:     0,
			Result:     wrapperspb.String("genuine"),
		}))

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "the genuine completion did not reach the callback after a stale delivery")
		}
		assert.Equal(t, "genuine", (<-respCh).GetResult().GetValue())
	})

	t.Run("watch fallback skips a completion of the other task type", func(t *testing.T) {
		t.Parallel()
		be, _ := newClusterTasksTestBackendPlaced(t, false)

		// A workflow instance whose ID equals an activity actor ID shares
		// that activity's executor actor. Its completion parks first, so
		// the activity's watch stream serves it.
		key := common.ActivityActorID("a7", 0)
		require.NoError(t, be.CompleteWorkflowTask(ctx, &protos.WorkflowResponse{InstanceId: key}))

		respCh := make(chan *protos.ActivityResponse, 2)
		errCh := make(chan error, 2)
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a7"},
			TaskId:           0,
		}, func(r *protos.ActivityResponse, err error) {
			respCh <- r
			errCh <- err
		})
		t.Cleanup(dereg)

		// The other type's completion is not for this waiter: it must not
		// settle the wait, with or without an error.
		select {
		case err := <-errCh:
			require.Failf(t, "the other task type's completion settled the wait", "err: %v", err)
		case <-time.After(500 * time.Millisecond):
		}

		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId: "a7",
			TaskId:     0,
			Result:     wrapperspb.String("genuine"),
		}))

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "the activity completion did not reach the callback")
		}
		assert.Equal(t, "genuine", (<-respCh).GetResult().GetValue())
	})
}

// reportAsync reports an activity result in the background. A report is
// answered only once a waiter took its result, or no waiter did within the
// executor's park timeout.
func reportAsync(ctx context.Context, be *ClusterTasksBackend, res *protos.ActivityResponse) <-chan error {
	done := make(chan error, 1)
	go func() { done <- be.CompleteActivityTask(ctx, res) }()
	return done
}
