/*
Copyright 2025 The Dapr Authors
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

package orchestrator

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/internal/placement"
	placementfake "github.com/dapr/dapr/pkg/actors/internal/placement/fake"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/kit/logger"
)

func Test_GetOrCreate(t *testing.T) {
	fact, err := New(t.Context(), Options{
		AppID:             "appID",
		ActivityActorType: "activity",
		WorkflowActorType: "workflow",
		ActorTypeBuilder:  common.NewActorTypeBuilder("ns"),
		Scheduler: func(context.Context, *backend.WorkflowWorkItem) error {
			return nil
		},
		Actors: fake.New(),
	})
	require.NoError(t, err)

	ff := fact.(*factory)
	assert.Equal(t, 0, mapLen(ff))

	assert.Equal(t, "appID", fact.GetOrCreate("foo1").(*orchestrator).signing.AppID)
	fact.GetOrCreate("foo2")
	fact.GetOrCreate("foo3")
	fact.GetOrCreate("foo3")
	fact.GetOrCreate("foo3")

	assert.Equal(t, 3, mapLen(ff))
	assert.True(t, fact.Exists("foo1"))
	assert.True(t, fact.Exists("foo2"))
	assert.True(t, fact.Exists("foo3"))
	assert.False(t, fact.Exists("foo4"))

	act := fact.GetOrCreate("foo3")
	require.NoError(t, act.Deactivate(t.Context()))
	assert.Equal(t, 2, mapLen(ff))
	assert.False(t, fact.Exists("foo3"))
	fact.GetOrCreate("foo3")
	assert.Equal(t, 3, mapLen(ff))
	assert.True(t, fact.Exists("foo2"))

	act = fact.GetOrCreate("foo1")
	require.NoError(t, act.Deactivate(t.Context()))
	act = fact.GetOrCreate("foo2")
	require.NoError(t, act.Deactivate(t.Context()))
	act = fact.GetOrCreate("foo3")
	require.NoError(t, act.Deactivate(t.Context()))
	assert.Equal(t, 0, mapLen(ff))
}

func Test_HaltAll(t *testing.T) {
	fact, err := New(t.Context(), Options{
		AppID:             "appID",
		ActivityActorType: "activity",
		WorkflowActorType: "workflow",
		ActorTypeBuilder:  common.NewActorTypeBuilder("ns"),
		Scheduler: func(context.Context, *backend.WorkflowWorkItem) error {
			return nil
		},
		Actors: fake.New(),
	})
	require.NoError(t, err)

	ff := fact.(*factory)
	assert.Equal(t, 0, mapLen(ff))

	fact.GetOrCreate("foo1")
	fact.GetOrCreate("foo2")
	fact.GetOrCreate("foo3")
	fact.GetOrCreate("foo4")
	fact.GetOrCreate("foo5")

	assert.Equal(t, 5, mapLen(ff))

	require.NoError(t, fact.HaltAll(t.Context()))
	assert.Equal(t, 0, mapLen(ff))
}

func Test_HaltNonHosted(t *testing.T) {
	hosted := map[string]bool{
		"foo1": true,
		"foo2": true,
		"foo5": true,
		"foo7": true,
	}

	pl := placementfake.New().WithIsActorHosted(func(_ context.Context, _, actorID string) bool {
		return hosted[actorID]
	})

	fact, err := New(t.Context(), Options{
		AppID:             "appID",
		ActivityActorType: "activity",
		WorkflowActorType: "workflow",
		ActorTypeBuilder:  common.NewActorTypeBuilder("ns"),
		Scheduler: func(context.Context, *backend.WorkflowWorkItem) error {
			return nil
		},
		Actors: fake.New().WithPlacement(func(context.Context) (placement.Interface, error) {
			return pl, nil
		}),
	})
	require.NoError(t, err)

	ff := fact.(*factory)
	assert.Equal(t, 0, mapLen(ff))

	fact.GetOrCreate("foo1")
	fact.GetOrCreate("foo2")
	fact.GetOrCreate("foo3")
	fact.GetOrCreate("foo4")
	fact.GetOrCreate("foo5")
	fact.GetOrCreate("foo6")
	fact.GetOrCreate("foo7")

	assert.Equal(t, 7, mapLen(ff))

	require.NoError(t, fact.HaltNonHosted(t.Context(), func(r *api.LookupActorRequest) bool {
		return pl.IsActorHosted(t.Context(), r.ActorType, r.ActorID)
	}))
	assert.Equal(t, 4, mapLen(ff))
}

func Test_Deactivate_concurrentInvokeNoWaitGroupRace(t *testing.T) {
	ff := newTestFactory(t)

	req := &internalsv1pb.InternalInvokeRequest{Message: &commonv1pb.InvokeRequest{Method: "unknown"}}
	noStream := func(*internalsv1pb.InternalInvokeResponse) (bool, error) { return false, nil }

	for i := range 50 {
		id := "foo" + strconv.Itoa(i)
		o := ff.GetOrCreate(id).(*orchestrator)
		unlock, err := o.lock.ContextLock(t.Context())
		require.NoError(t, err)
		// releaseCh closes once Deactivate is about to retry the lock.
		releaseCh, _ := o.lock.Stall()

		var wg sync.WaitGroup
		wg.Go(func() { assert.NoError(t, o.Deactivate(t.Context())) })
		<-releaseCh

		for range 4 {
			wg.Go(func() {
				err := o.InvokeReminder(t.Context(), &api.Reminder{Name: "unknown"})
				assertClosedOrRanBefore(t, err, "unknown reminder type")
			})
			wg.Go(func() {
				_, err := o.InvokeMethod(t.Context(), req)
				assertClosedOrRanBefore(t, err, "no such method")
			})
			wg.Go(func() {
				err := o.InvokeStream(t.Context(), req, noStream)
				assertClosedOrRanBefore(t, err, "unsupported stream method")
			})
		}
		unlock()
		wg.Wait()

		assert.False(t, ff.Exists(id))
	}
}

func Test_Deactivate_refusesLateInvocations(t *testing.T) {
	ff := newTestFactory(t)

	req := &internalsv1pb.InternalInvokeRequest{Message: &commonv1pb.InvokeRequest{Method: "unknown"}}
	noStream := func(*internalsv1pb.InternalInvokeResponse) (bool, error) { return false, nil }

	for i := range 100 {
		o := ff.GetOrCreate("foo" + strconv.Itoa(i)).(*orchestrator)
		require.NoError(t, o.Deactivate(t.Context()))

		err := o.InvokeReminder(t.Context(), &api.Reminder{Name: "unknown"})
		require.Truef(t, targeterrors.IsClosed(err), "reminder on a retired instance must fail closed, got: %v", err)
		_, err = o.InvokeMethod(t.Context(), req)
		require.Truef(t, targeterrors.IsClosed(err), "method on a retired instance must fail closed, got: %v", err)
		err = o.InvokeStream(t.Context(), req, noStream)
		require.Truef(t, targeterrors.IsClosed(err), "stream on a retired instance must fail closed, got: %v", err)
	}
}

// A caller that took the lock before Deactivate ran a normal turn; any other
// must fail closed. Called from goroutines, so it must not FailNow.
func assertClosedOrRanBefore(t *testing.T, err error, ranBefore string) {
	t.Helper()
	if !targeterrors.IsClosed(err) {
		assert.ErrorContains(t, err, ranBefore)
	}
}

func newTestFactory(t *testing.T) *factory {
	t.Helper()
	fact, err := New(t.Context(), Options{
		AppID:             "appID",
		ActivityActorType: "activity",
		WorkflowActorType: "workflow",
		ActorTypeBuilder:  common.NewActorTypeBuilder("ns"),
		Resiliency:        resiliency.New(logger.NewLogger("test")),
		Scheduler: func(context.Context, *backend.WorkflowWorkItem) error {
			return nil
		},
		Actors: fake.New(),
	})
	require.NoError(t, err)
	return fact.(*factory)
}

func mapLen(ff *factory) int {
	var i int
	ff.table.Range(func(any, any) bool {
		i++
		return true
	})
	return i
}

func Test_Deactivate_streamDeactivationReasons(t *testing.T) {
	tests := map[string]struct {
		deactivate func(*orchestrator, context.Context) error
		code       codes.Code
	}{
		"actor-lifecycle": {
			deactivate: (*orchestrator).Deactivate,
			code:       codes.Unavailable,
		},
		"workflow-driven": {
			deactivate: (*orchestrator).DeactivateWorkflowDriven,
			code:       codes.Unknown,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newWakeHarness(t, name+"-stream-wf", true)
			h.primeRunning(t, name+"-stream-wf", 0)

			req := &internalsv1pb.InternalInvokeRequest{
				Message: &commonv1pb.InvokeRequest{
					Method: todo.WaitForRuntimeStatus,
				},
			}

			errCh := make(chan error, 1)
			go func() {
				errCh <- h.orch.InvokeStream(t.Context(), req, func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
					return false, nil
				})
			}()

			assert.Eventually(t, func() bool {
				unlock, err := h.orch.lock.ContextLock(t.Context())
				if err != nil {
					return false
				}
				defer unlock()
				return len(h.orch.streamFns) == 1
			}, time.Second*5, time.Millisecond*10)

			require.NoError(t, tc.deactivate(h.orch, t.Context()))

			select {
			case err := <-errCh:
				require.Error(t, err)
				assert.True(t, targeterrors.IsClosed(err))
				assert.Equal(t, tc.code, status.Code(err))
				assert.Contains(t, err.Error(), "actor is closed, cannot handle deactivated")
			case <-time.After(time.Second * 5):
				t.Fatal("timed out waiting for stream to close")
			}
		})
	}
}

func Test_ReapIdle_closesActiveStreamWithUnavailable(t *testing.T) {
	t.Setenv("DAPR_WORKFLOW_REAPER_SCAN_INTERVAL", "10ms")
	t.Setenv("DAPR_WORKFLOW_REAPER_IDLE_TTL", "1m")

	h := newWakeHarness(t, "reap-stream-wf", true)
	h.primeRunning(t, "reap-stream-wf", 0)

	req := &internalsv1pb.InternalInvokeRequest{
		Message: &commonv1pb.InvokeRequest{
			Method: todo.WaitForRuntimeStatus,
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.orch.InvokeStream(t.Context(), req, func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
			return false, nil
		})
	}()

	require.Eventually(t, func() bool {
		unlock, err := h.orch.lock.ContextLock(t.Context())
		if err != nil {
			return false
		}
		defer unlock()
		return len(h.orch.streamFns) == 1
	}, time.Second*5, time.Millisecond*10)

	// Age lastActive past the 1m idle TTL now that the stream is registered.
	h.orch.lastActive.Store(time.Now().Add(-2 * time.Minute).UnixNano())

	select {
	case err := <-errCh:
		require.Error(t, err)
		assert.True(t, targeterrors.IsClosed(err))
		assert.Equal(t, codes.Unavailable, status.Code(err))
		assert.Contains(t, err.Error(), "actor is closed, cannot handle deactivated")
	case <-time.After(time.Second * 5):
		t.Fatal("timed out waiting for idle reaper to close stream")
	}
}
