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
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorerrors "github.com/dapr/dapr/pkg/actors/errors"
	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	"github.com/dapr/dapr/pkg/messages"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
)

// Test_reportSentAgainWhenOwnerRetires: the result parks on the key's owner
// before the waiting daprd learns that the key moved there, and the key then
// moves on before the waiter watches. The owner drops the result rather than
// handing it off, and the daprd the worker reported to sends it again, to the
// newest owner, where the waiter takes it. The report is answered only then.
func Test_reportSentAgainWhenOwnerRetires(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)
	c := newMoveCluster(t, 3)
	w := c.waitActivity(t, 0, id)

	c.move(key, 1)
	done := reportAsync(t.Context(), c.hosts[2].be, &protos.ActivityResponse{
		InstanceId: id,
		Result:     wrapperspb.String("ok"),
	})
	require.Eventually(t, func() bool { return c.hosts[1].factory.Exists(key) },
		5*time.Second, 10*time.Millisecond)
	select {
	case err := <-done:
		require.Failf(t, "the report was answered before a waiter took its result", "err=%v", err)
	case <-time.After(100 * time.Millisecond):
	}

	c.move(key, 2)
	c.disseminate(t)
	w.requireResult(t, "ok")
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the report was not answered once the waiter took its result")
	}

	select {
	case got := <-w.results:
		require.Failf(t, "the result reached the waiter twice", "got %q", got)
	case <-time.After(200 * time.Millisecond):
	}
}

// Test_followerGivesUpWhenOwnerUnreachable: the waiting daprd cannot reach
// the key's owner. Once every attempt to watch it has failed for the follow
// timeout, the wait ends as cancelled, so the activity runs again.
func Test_followerGivesUpWhenOwnerUnreachable(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)
	c := newMoveCluster(t, 2)
	c.hosts[0].be.followTimeout = 300 * time.Millisecond
	c.unreachable.Store(true)
	w := c.waitActivity(t, 0, id)

	c.move(key, 1)
	c.disseminate(t)
	select {
	case err := <-w.errs:
		require.ErrorIs(t, err, api.ErrTaskCancelled)
	case got := <-w.results:
		require.Failf(t, "the wait settled with a result", "got %q", got)
	case <-time.After(10 * time.Second):
		require.Fail(t, "the follower did not give up while the key's owner was unreachable")
	}
}

// Test_followerGivesUpWhenWatchHangs: every watch stream to the key's owner
// hangs without an answer. No attempt fails, and the follower still gives up
// once no stream was confirmed for its timeout.
func Test_followerGivesUpWhenWatchHangs(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)
	c := newMoveCluster(t, 2)
	c.hosts[0].be.followTimeout = 300 * time.Millisecond
	c.hang.Store(true)
	w := c.waitActivity(t, 0, id)

	c.move(key, 1)
	c.disseminate(t)
	requireGaveUp(t, w, "the follower did not give up while its watch streams hung")
}

// Test_followerGivesUpWhenWatchesFailSlowly: every watch stream fails after a
// while open, longer than a stream that failed at once would take, without
// reaching the owner. The follower gives up.
func Test_followerGivesUpWhenWatchesFailSlowly(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)
	c := newMoveCluster(t, 2)
	c.hosts[0].be.followTimeout = time.Second
	c.failAfter.Store(int64(2500 * time.Millisecond))
	w := c.waitActivity(t, 0, id)

	c.move(key, 1)
	c.disseminate(t)
	requireGaveUp(t, w, "the follower did not give up while its watch streams failed slowly")
}

// Test_followerWaitsOnConfirmedWatch: the owner confirms the watch, and then
// nothing happens for many times the follow timeout, as while the activity
// runs. The follower keeps waiting, and takes the result when it comes.
func Test_followerWaitsOnConfirmedWatch(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)
	c := newMoveCluster(t, 2)
	c.hosts[0].be.followTimeout = 200 * time.Millisecond
	w := c.waitActivity(t, 0, id)

	c.move(key, 1)
	c.disseminate(t)
	select {
	case err := <-w.errs:
		require.Failf(t, "the follower gave up on a confirmed watch", "%v", err)
	case <-time.After(2 * time.Second):
	}

	c.complete(t, t.Context(), 1, id, "done")
	select {
	case got := <-w.results:
		assert.Equal(t, "done", got)
	case err := <-w.errs:
		require.Failf(t, "the wait failed", "%v", err)
	case <-time.After(10 * time.Second):
		require.Fail(t, "the result did not reach the follower")
	}
}

// Test_followerGivesUpWhenWatchHangsAfterContact: the follower's watch was
// confirmed, then the key moves on and every new stream hangs. The follower
// gives up once no stream was confirmed for its timeout from then.
func Test_followerGivesUpWhenWatchHangsAfterContact(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)
	c := newMoveCluster(t, 3)
	c.hosts[0].be.followTimeout = 300 * time.Millisecond
	w := c.waitActivity(t, 0, id)

	c.move(key, 1)
	c.disseminate(t)
	select {
	case err := <-w.errs:
		require.Failf(t, "the follower gave up on a confirmed watch", "%v", err)
	case <-time.After(time.Second):
	}

	c.hang.Store(true)
	c.move(key, 2)
	c.disseminate(t)
	requireGaveUp(t, w, "the follower did not give up once its watch streams hung")
}

// Test_followerStopsWhenKeyReturnsWhileWatchHangs: the key moves away, the
// follower's watch stream hangs, and the key moves back before the follow
// timeout. The follower does not give up at the timeout: the result arrives
// here, and the activity is not run again.
func Test_followerStopsWhenKeyReturnsWhileWatchHangs(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)
	c := newMoveCluster(t, 2)
	c.hosts[0].be.followTimeout = 500 * time.Millisecond
	c.hang.Store(true)
	w := c.waitActivity(t, 0, id)

	c.move(key, 1)
	c.disseminate(t)
	require.Eventually(t, func() bool { return c.watches.Load() > 0 }, 5*time.Second, time.Millisecond)
	c.move(key, 0)
	c.disseminate(t)

	select {
	case err := <-w.errs:
		require.Failf(t, "the follower gave up although the key was back", "%v", err)
	case <-time.After(2 * time.Second):
	}
	c.complete(t, t.Context(), 0, id, "done")
	select {
	case got := <-w.results:
		assert.Equal(t, "done", got)
	case err := <-w.errs:
		require.Failf(t, "the wait failed", "%v", err)
	case <-time.After(10 * time.Second):
		require.Fail(t, "the result did not reach the wait")
	}
}

// Test_followerTrustsOwnerThatPredatesConfirmations: the key's owner runs a
// build that never confirms a watch, as during a rolling upgrade, and the
// activity runs for many times the follow timeout. The follower keeps
// waiting on the healthy stream, and takes the result when it comes.
func Test_followerTrustsOwnerThatPredatesConfirmations(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)
	c := newMoveCluster(t, 2)
	c.hosts[0].be.followTimeout = 3 * time.Second
	c.oldOwners.Store(true)
	w := c.waitActivity(t, 0, id)

	c.move(key, 1)
	c.disseminate(t)
	select {
	case err := <-w.errs:
		require.Failf(t, "the follower gave up on an owner that predates confirmations", "%v", err)
	case <-time.After(7 * time.Second):
	}

	c.complete(t, t.Context(), 1, id, "done")
	select {
	case got := <-w.results:
		assert.Equal(t, "done", got)
	case err := <-w.errs:
		require.Failf(t, "the wait failed", "%v", err)
	case <-time.After(10 * time.Second):
		require.Fail(t, "the result did not reach the follower")
	}
}

func requireGaveUp(t *testing.T, w *activityWait, msg string) {
	t.Helper()
	select {
	case err := <-w.errs:
		require.ErrorIs(t, err, api.ErrTaskCancelled)
	case got := <-w.results:
		require.Failf(t, "the wait settled with a result", "got %q", got)
	case <-time.After(10 * time.Second):
		require.Fail(t, msg)
	}
}

func Test_followContact(t *testing.T) {
	t.Parallel()

	t.Run("an attempt never confirmed is cancelled at the timeout", func(t *testing.T) {
		t.Parallel()
		c := newFollowContact(100 * time.Millisecond)
		defer c.stop()
		ctx, cancel := context.WithCancel(t.Context())
		c.attempt(cancel)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			require.Fail(t, "the attempt was not cancelled")
		}
		assert.True(t, c.lost())
	})

	t.Run("a confirmed attempt is not cancelled", func(t *testing.T) {
		t.Parallel()
		c := newFollowContact(100 * time.Millisecond)
		defer c.stop()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c.attempt(cancel)
		c.confirmed()
		select {
		case <-ctx.Done():
			require.Fail(t, "a confirmed attempt was cancelled")
		case <-time.After(500 * time.Millisecond):
		}
		assert.False(t, c.lost())
	})

	t.Run("the time counts across failed attempts", func(t *testing.T) {
		t.Parallel()
		c := newFollowContact(300 * time.Millisecond)
		defer c.stop()
		start := time.Now()
		for {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			c.attempt(cancel)
			<-ctx.Done()
			cancel()
			if c.lost() {
				break
			}
			c.ended()
			require.Less(t, time.Since(start), 5*time.Second, "the attempts were never given up")
		}
		assert.GreaterOrEqual(t, time.Since(start), 250*time.Millisecond)
	})

	t.Run("an expiry does not outlive its attempt", func(t *testing.T) {
		t.Parallel()
		c := newFollowContact(100 * time.Millisecond)
		defer c.stop()
		ctx, cancel := context.WithCancel(t.Context())
		c.attempt(cancel)
		<-ctx.Done()
		require.True(t, c.lost())
		// The owner answered as the time ran out, so the follower went on.
		c.confirmed()
		c.ended()
		_, cancel = context.WithCancel(t.Context())
		defer cancel()
		c.attempt(cancel)
		assert.False(t, c.lost(), "the expiry of an earlier attempt counted for the next")
	})

	t.Run("the end of a confirmed stream starts the time again", func(t *testing.T) {
		t.Parallel()
		c := newFollowContact(300 * time.Millisecond)
		defer c.stop()
		_, cancel := context.WithCancel(t.Context())
		c.attempt(cancel)
		c.confirmed()
		time.Sleep(400 * time.Millisecond)
		c.ended()
		ctx, cancel := context.WithCancel(t.Context())
		c.attempt(cancel)
		select {
		case <-ctx.Done():
			require.Fail(t, "the time did not start again at the end of the confirmed stream")
		case <-time.After(150 * time.Millisecond):
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			require.Fail(t, "the attempt was not cancelled")
		}
		assert.True(t, c.lost())
	})
}

func Test_notDelivered(t *testing.T) {
	t.Parallel()

	for _, err := range []error{
		actorerrors.ErrCreatingActor,
		messages.ErrActorNoAddress.WithFormat("x"),
		targeterrors.NewClosed("executor"),
		fmt.Errorf("wrapped: %w", targeterrors.NewClosed("executor")),
		status.Error(codes.Internal, "error invoke actor method: remote actor moved"),
		status.Error(codes.Unknown, "actor is closed, cannot handle executor"),
		status.Error(codes.Internal, "failed to invoke: placement is disseminating"),
		fmt.Errorf("failed to lookup actor: %w", errors.New("no table")),
	} {
		assert.True(t, notDelivered(err), "%v", err)
	}
	for _, err := range []error{
		status.Error(codes.Unavailable, "connection reset"),
		status.Error(codes.DeadlineExceeded, "deadline exceeded"),
		errors.New("unexpected EOF"),
	} {
		assert.False(t, notDelivered(err), "%v", err)
	}
}

// TestCompleteDurablyAfterFailedAttempt: a workflow-turn attempt that failed
// without delivering anything does not make the answer Aborted, as one that
// may have delivered does. An activity attempt never does: its result is kept
// until a waiter takes it.
func TestCompleteDurablyAfterFailedAttempt(t *testing.T) {
	t.Parallel()

	notDeliveredErr := fmt.Errorf("%w: %w", errNotDelivered, targeterrors.NewClosed("executor"))
	mayHaveDelivered := status.Error(codes.Unavailable, "connection reset")
	for name, tc := range map[string]struct {
		taskType string
		first    error
		aborted  bool
	}{
		"workflow, not delivered":      {executor.TaskTypeWorkflow, notDeliveredErr, false},
		"workflow, may have delivered": {executor.TaskTypeWorkflow, mayHaveDelivered, true},
		"activity, not delivered":      {executor.TaskTypeActivity, notDeliveredErr, false},
		"activity, may have delivered": {executor.TaskTypeActivity, mayHaveDelivered, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			abe := newDurableBackend()
			var calls int
			err := abe.completeDurably(t.Context(), tc.taskType, "k", "t", func() error {
				calls++
				if calls == 1 {
					return tc.first
				}
				return nil
			})
			if tc.aborted {
				assert.Equal(t, codes.Aborted, status.Code(err))
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, 2, calls)
		})
	}
}

// TestReportLostForTestFailsTheReport: the test injection fails a report with
// Unavailable, without retrying it, so the worker sees the failure.
// Test_reportWaitsOneParkTimeoutInAll: a report sends what is left of its one
// park timeout with each kept call, and once that is spent sends none left,
// so the owner keeps the result for a later waiter and answers at once.
func Test_reportWaitsOneParkTimeoutInAll(t *testing.T) {
	t.Parallel()

	var lock sync.Mutex
	var md map[string]*internalsv1pb.ListStringValue
	routerFake := routerfake.New().
		WithCallWithoutRetriesFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			lock.Lock()
			md = req.GetMetadata()
			lock.Unlock()
			return &internalsv1pb.InternalInvokeResponse{Status: &internalsv1pb.Status{}}, nil
		})
	be, err := NewClusterTasksBackend(ClusterTasksBackendOptions{
		Actors: actorsfake.New().WithRouter(func(context.Context) (router.Interface, error) {
			return routerFake, nil
		}),
		ExecutorActorType: moveTestExecutorType,
		Pending:           pending.New(),
	})
	require.NoError(t, err)

	ctx := withKeepUntil(t.Context(), time.Now().Add(5*time.Second))
	require.NoError(t, be.completeTask(ctx, executor.TaskTypeActivity, "wf::0::0", "t", []byte("r")))
	lock.Lock()
	require.Contains(t, md, executor.MetadataKeep)
	left, err := strconv.ParseInt(md[executor.MetadataKeepFor].GetValues()[0], 10, 64)
	lock.Unlock()
	require.NoError(t, err)
	assert.LessOrEqual(t, left, int64(5000))
	assert.Positive(t, left)

	ctx = withKeepUntil(t.Context(), time.Now().Add(-time.Second))
	require.NoError(t, be.completeTask(ctx, executor.TaskTypeActivity, "wf::0::0", "t", []byte("r")))
	lock.Lock()
	defer lock.Unlock()
	require.Contains(t, md, executor.MetadataKeep)
	assert.Equal(t, []string{"0"}, md[executor.MetadataKeepFor].GetValues(), "a report that waited its park timeout asked to wait again")
	assert.Contains(t, md, executor.MetadataDelivery)
}

func Test_reportDeliveryID(t *testing.T) {
	t.Parallel()

	id := reportDeliveryID("wf::0::0", "t1", []byte("r"))
	assert.Equal(t, id, reportDeliveryID("wf::0::0", "t1", []byte("r")), "a report sent again must keep its delivery ID")
	for _, other := range []string{
		reportDeliveryID("wf::1::0", "t1", []byte("r")),
		reportDeliveryID("wf::0::0", "t2", []byte("r")),
		reportDeliveryID("wf::0::0", "t1", []byte("s")),
		reportDeliveryID("wf::0::0t1", "", []byte("r")),
	} {
		assert.NotEqual(t, id, other)
	}
}
