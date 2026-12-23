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
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report/reporttest"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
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
	return newClusterTasksTestBackendWith(t, local, nil, nil)
}

// newClusterTasksTestBackendWith is newClusterTasksTestBackendPlaced with the
// executor actor's report rows and the backend's durables.
func newClusterTasksTestBackendWith(t *testing.T, local bool, reports *report.Store, durables *todo.Durables) (*ClusterTasksBackend, targets.Factory) {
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
		Durables:  durables,
		Reports:   reports,
	})
	require.NoError(t, err)

	be, err := NewClusterTasksBackend(ClusterTasksBackendOptions{
		Actors:            actorsFake,
		ExecutorActorType: executorType,
		Pending:           p,
		Durables:          durables,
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

	t.Run("an activity waiter registers for its dispatch", func(t *testing.T) {
		t.Parallel()
		be := newClusterTasksTestBackend(t)
		be.dispatchOf = func(key string) any { return "dispatch of " + key }

		t.Cleanup(be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a1"},
			TaskId:           0,
		}, func(*protos.ActivityResponse, error) {}))
		t.Cleanup(be.OnWorkflowTaskCompletion(&protos.WorkflowRequest{InstanceId: "w1"}, func(*protos.WorkflowResponse, error) {}))

		var activity, workflow any
		be.pending.DeliverCheckedIf(executor.PendingKey(executor.TaskTypeActivity, common.ActivityActorID("a1", 0)), nil, func(d any) bool {
			activity = d
			return false
		})
		be.pending.DeliverCheckedIf(executor.PendingKey(executor.TaskTypeWorkflow, "w1"), nil, func(d any) bool {
			workflow = d
			return false
		})
		assert.Equal(t, "dispatch of "+common.ActivityActorID("a1", 0), activity)
		assert.Nil(t, workflow)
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

	t.Run("a parked completion is not claimed at registration", func(t *testing.T) {
		t.Parallel()
		be := newClusterTasksTestBackend(t)

		// No waiter registered: the completion parks on the co-located
		// executor actor, as a stale completion of a superseded attempt does.
		// The engine registers before it sends the work item, so it is
		// another dispatch's: it stays for that dispatch's watch stream.
		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId: "a2",
			TaskId:     0,
			Result:     wrapperspb.String("stale"),
		}))

		var resp *protos.ActivityResponse
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a2"},
			TaskId:           0,
		}, func(r *protos.ActivityResponse, _ error) {
			resp = r
		})
		t.Cleanup(dereg)
		assert.Nil(t, resp, "registration claims nothing")
		assert.Equal(t, 1, be.pending.Len())

		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId: "a2",
			TaskId:     0,
			Result:     wrapperspb.String("genuine"),
		}))
		assert.Equal(t, "genuine", resp.GetResult().GetValue())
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

	t.Run("a parked cancellation is not claimed at registration", func(t *testing.T) {
		t.Parallel()
		be := newClusterTasksTestBackend(t)

		// A cancellation parked before the registration is another
		// dispatch's: the dispatcher cancels its own dispatch in its
		// pending map, which the engine registers before it sends the work
		// item.
		require.NoError(t, be.CancelActivityTask(ctx, "a4", 0))

		fired := false
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a4"},
			TaskId:           0,
		}, func(*protos.ActivityResponse, error) {
			fired = true
		})
		t.Cleanup(dereg)
		assert.False(t, fired)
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

	t.Run("non-local placement falls back to the watch stream", func(t *testing.T) {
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

		assert.Equal(t, 0, be.pending.Len(), "watch fallback must not hold a pending-map registration")

		require.NoError(t, be.CompleteWorkflowTask(ctx, &protos.WorkflowResponse{
			InstanceId: "w2",
		}))

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-ctx.Done():
			require.Fail(t, "timed out waiting for the watch-stream delivery")
		}
		assert.Equal(t, "w2", (<-respCh).GetInstanceId())
	})

	t.Run("watch fallback keeps watching after a stale delivery", func(t *testing.T) {
		t.Parallel()
		be, execFactory := newClusterTasksTestBackendPlaced(t, false)

		// A superseded attempt's completion is parked on the executor actor
		// before the new attempt registers, so the watch stream serves it
		// first. Activity waiters no longer watch (see onActivityCompletion);
		// a workflow waiter does.
		require.NoError(t, be.CompleteWorkflowTask(ctx, &protos.WorkflowResponse{
			InstanceId:   "a6",
			CustomStatus: wrapperspb.String("stale"),
		}))

		respCh := make(chan *protos.WorkflowResponse, 2)
		errCh := make(chan error, 2)
		proceed := make(chan struct{})
		// Release the callback even if an assertion below fails first.
		closeProceed := sync.OnceFunc(func() { close(proceed) })
		t.Cleanup(closeProceed)
		dereg := be.OnWorkflowTaskCompletion(&protos.WorkflowRequest{
			InstanceId: "a6",
		}, func(r *protos.WorkflowResponse, err error) {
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
		assert.Equal(t, "stale", (<-respCh).GetCustomStatus().GetValue())

		// The stream that served the stale completion deactivates its
		// executor actor. Let the deactivation finish before the callback
		// returns, so the next watch lands on a fresh actor.
		assert.Eventually(t, func() bool {
			return !execFactory.Exists("a6")
		}, 5*time.Second, 10*time.Millisecond)

		// durabletask discards the stale delivery by its completion token and
		// keeps the registration armed: the genuine completion must still
		// reach the callback.
		closeProceed()
		require.NoError(t, be.CompleteWorkflowTask(ctx, &protos.WorkflowResponse{
			InstanceId:   "a6",
			CustomStatus: wrapperspb.String("genuine"),
		}))

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "the genuine completion did not reach the callback after a stale delivery")
		}
		assert.Equal(t, "genuine", (<-respCh).GetCustomStatus().GetValue())
	})

	t.Run("an activity result with no waiter is written as a report row, with a report row outcome", func(t *testing.T) {
		t.Parallel()
		st := reporttest.New()
		durables := todo.NewDurables()
		be, _ := newClusterTasksTestBackendWith(t, true, report.New(st.Actors(), "dapr.internal.default.test.activity"), durables)

		key := common.ActivityActorID("a10", 1)
		receipt := durables.Expect(executor.TaskTypeActivity, key, "tok")
		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId:      "a10",
			TaskId:          1,
			Result:          wrapperspb.String("ok"),
			CompletionToken: "tok",
		}))
		durable := receipt.Close()
		require.NotNil(t, durable)
		assert.True(t, durable.ReportRow(), "a report row is not a save in the workflow")
		assert.NotNil(t, st.Raw("dapr.internal.default.test.activity", key, "report"))
	})

	t.Run("a result the local waiter discards is forwarded and written as a row", func(t *testing.T) {
		t.Parallel()
		st := reporttest.New()
		be, _ := newClusterTasksTestBackendWith(t, true, report.New(st.Actors(), "dapr.internal.default.test.activity"), nil)
		be.checkDelivery = func(_ string, deliver func()) bool {
			deliver()
			return false
		}

		var deliveries int
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a11"},
			TaskId:           1,
		}, func(*protos.ActivityResponse, error) { deliveries++ })
		t.Cleanup(dereg)

		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId:      "a11",
			TaskId:          1,
			Result:          wrapperspb.String("newer dispatch"),
			CompletionToken: "newer",
		}))
		assert.Equal(t, 2, deliveries, "tried locally, then at the key's owner")
		assert.NotNil(t, st.Raw("dapr.internal.default.test.activity", common.ActivityActorID("a11", 1), "report"))
	})

	t.Run("a row keeps the time its completion call received the result", func(t *testing.T) {
		t.Parallel()
		st := reporttest.New()
		reports := report.New(st.Actors(), "dapr.internal.default.test.activity")
		be, _ := newClusterTasksTestBackendWith(t, false, reports, nil)
		received := time.Now().Add(-time.Minute).Truncate(time.Millisecond)

		require.NoError(t, be.CompleteActivityTask(withReceived(ctx, received), &protos.ActivityResponse{
			InstanceId:      "a12",
			TaskId:          1,
			Result:          wrapperspb.String("result"),
			CompletionToken: "tok",
		}))
		row, _, err := reports.Load(ctx, common.ActivityActorID("a12", 1))
		require.NoError(t, err)
		require.Len(t, row.Reports, 1)
		assert.Equal(t, received, row.Reports[0].SavedAt())
	})

	t.Run("activity waiter whose executor is elsewhere stays registered and is reported", func(t *testing.T) {
		t.Parallel()
		be, _ := newClusterTasksTestBackendPlaced(t, false)
		var reported []string
		be.onNonLocal = func(key string, _ any) { reported = append(reported, key) }

		var resp *protos.ActivityResponse
		dereg := be.OnActivityCompletion(&protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "a9"},
			TaskId:           2,
		}, func(r *protos.ActivityResponse, err error) {
			require.NoError(t, err)
			resp = r
		})
		t.Cleanup(dereg)

		assert.Equal(t, []string{common.ActivityActorID("a9", 2)}, reported)
		assert.Equal(t, 1, be.pending.Len(), "no watch stream replaces the registration")

		// A result reported to this daprd still reaches the waiter directly.
		require.NoError(t, be.CompleteActivityTask(ctx, &protos.ActivityResponse{
			InstanceId: "a9",
			TaskId:     2,
			Result:     wrapperspb.String("ok"),
		}))
		require.NotNil(t, resp)
		assert.Equal(t, "ok", resp.GetResult().GetValue())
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

// A result its row refused is counted as report_refused, not report_row: its
// activity runs again. A result with no completion token, never written, is
// counted as report_tokenless.
func TestCompleteActivityTaskCountsRefusedRoute(t *testing.T) {
	routes := routeCounts(t)
	st := reporttest.New()
	const activityType = "dapr.internal.default.test.activity"
	reports := report.New(st.Actors(), activityType)
	be, _ := newClusterTasksTestBackendWith(t, false, reports, nil)
	full := make([]report.Report, 0, 4)
	for i := range 4 {
		full = append(full, report.Report{Response: []byte{byte(i)}, SavedMs: time.Now().UnixMilli()})
	}
	st.Put(activityType, common.ActivityActorID("a13", 1), "report", report.Row{Reports: full})

	require.NoError(t, be.CompleteActivityTask(t.Context(), &protos.ActivityResponse{InstanceId: "a13", TaskId: 1, CompletionToken: "t1", Result: wrapperspb.String("does not fit")}))
	require.NoError(t, be.CompleteActivityTask(t.Context(), &protos.ActivityResponse{InstanceId: "a14", TaskId: 1, CompletionToken: "t2", Result: wrapperspb.String("fits")}))
	require.NoError(t, be.CompleteActivityTask(t.Context(), &protos.ActivityResponse{InstanceId: "a15", TaskId: 1, Result: wrapperspb.String("no token")}))
	assert.Equal(t, int64(1), routes(diag.CompletionRouteReportRefused))
	assert.Equal(t, int64(1), routes(diag.CompletionRouteReportRow))
	assert.Equal(t, int64(1), routes(diag.CompletionRouteReportTokenless))
}
