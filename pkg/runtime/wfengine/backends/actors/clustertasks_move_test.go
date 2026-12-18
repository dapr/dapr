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
	"sync"
	"sync/atomic"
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
	"github.com/dapr/durabletask-go/api/protos"
)

const moveTestExecutorType = "dapr.internal.default.test.executor"

// moveCluster runs several daprds' ClusterTasksBackends and executor actor
// factories in one process. Placement is a table of executor actor ID to
// host, which a test changes to move a key. A router call goes to the
// executor factory of the key's owner, as the real router does.
type moveCluster struct {
	mu     sync.Mutex
	owners map[string]int
	hosts  []*moveHost

	// lookup, when set, answers a host's placement lookups instead of the
	// table.
	lookup func(host int, id string) bool
	// watches counts the watch streams opened on any executor actor.
	watches atomic.Int32
	// breaks is how many of the next watch streams break after the
	// executor actor's send, before the watcher reads what it was sent.
	breaks atomic.Int32
	// unreachable makes every watch stream fail before it reaches an
	// executor actor, as when the key's owner cannot be reached.
	unreachable atomic.Bool
	// hang makes every watch stream hang before it reaches an executor
	// actor, until its context ends, as on a network that drops packets.
	hang atomic.Bool
	// failAfter, when set, makes every watch stream fail that long after it
	// opened, before it reaches an executor actor.
	failAfter atomic.Int64
	// oldOwners makes the executor actors behave as builds that predate
	// watch confirmations and acknowledgements.
	oldOwners atomic.Bool
}

type moveHost struct {
	be      *ClusterTasksBackend
	factory targets.Factory
}

func newMoveCluster(t *testing.T, n int) *moveCluster {
	t.Helper()

	c := &moveCluster{owners: make(map[string]int)}
	for i := range n {
		p := pending.New()
		h := new(moveHost)

		call := func(ctx context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			if c.oldOwners.Load() && req.GetMessage().GetMethod() == executor.MethodAck {
				return nil, errors.New("unknown method: " + executor.MethodAck)
			}
			for {
				res, err := c.factoryOf(req.GetActor().GetActorId()).GetOrCreate(req.GetActor().GetActorId()).InvokeMethod(ctx, req)
				if !targetserrors.IsClosed(err) || ctx.Err() != nil {
					return res, err
				}
			}
		}
		routerFake := routerfake.New().
			WithCallFn(call).
			WithCallWithoutRetriesFn(call).
			WithCallStreamFn(func(ctx context.Context, req *internalsv1pb.InternalInvokeRequest, stream func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
				c.watches.Add(1)
				if c.oldOwners.Load() {
					delete(req.GetMetadata(), executor.MetadataWatchConfirm)
					delete(req.GetMetadata(), executor.MetadataWatchAcks)
				}
				if c.unreachable.Load() {
					return errors.New("the key's owner is unreachable")
				}
				if c.hang.Load() {
					<-ctx.Done()
					return ctx.Err()
				}
				if d := time.Duration(c.failAfter.Load()); d > 0 {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(d):
						return errors.New("the watch stream to the key's owner timed out")
					}
				}
				if c.breaks.Add(-1) >= 0 {
					var sent bool
					err := c.factoryOf(req.GetActor().GetActorId()).GetOrCreate(req.GetActor().GetActorId()).InvokeStream(ctx, req,
						func(*internalsv1pb.InternalInvokeResponse) (bool, error) {
							sent = true
							return true, nil
						})
					if sent {
						return errors.New("watch stream broke after the send")
					}
					return err
				}
				c.breaks.Store(0)
				id := req.GetActor().GetActorId()
				owner := c.ownerOf(id)
				for {
					err := c.hosts[owner].factory.GetOrCreate(id).InvokeStream(ctx, req, stream)
					if !targetserrors.IsClosed(err) || ctx.Err() != nil {
						return err
					}
					// The real router retries "remote actor moved" a few
					// times before it returns it. The fake returns it at
					// once, so the tests show the waiter recovers when the
					// router gives up, however late the table arrives.
					if c.ownerOf(id) != owner {
						return err
					}
				}
			})
		actorsFake := actorsfake.New().
			WithRouter(func(context.Context) (router.Interface, error) {
				return routerFake, nil
			}).
			WithPlacementLookupActor(func(_ context.Context, req *actorsapi.LookupActorRequest) (*actorsapi.LookupActorResponse, error) {
				c.mu.Lock()
				lookup := c.lookup
				c.mu.Unlock()
				if lookup != nil {
					return &actorsapi.LookupActorResponse{Local: lookup(i, req.ActorID)}, nil
				}
				return &actorsapi.LookupActorResponse{Local: c.ownerOf(req.ActorID) == i}, nil
			})

		var err error
		h.factory, err = executor.New(t.Context(), executor.Options{
			Actors:    actorsFake,
			ActorType: moveTestExecutorType,
			Pending:   p,
		})
		require.NoError(t, err)
		h.be, err = NewClusterTasksBackend(ClusterTasksBackendOptions{
			Actors:            actorsFake,
			ExecutorActorType: moveTestExecutorType,
			Pending:           p,
		})
		require.NoError(t, err)
		c.hosts = append(c.hosts, h)
	}
	return c
}

// ownerOf returns the host that owns id; host 0 owns every key not moved.
func (c *moveCluster) ownerOf(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.owners[id]
}

func (c *moveCluster) factoryOf(id string) targets.Factory {
	return c.hosts[c.ownerOf(id)].factory
}

// move gives id to host to, without telling any host yet.
func (c *moveCluster) move(id string, to int) {
	c.mu.Lock()
	c.owners[id] = to
	c.mu.Unlock()
}

// disseminate runs the halt of non-hosted actors that every host runs when
// placement disseminates a new table.
func (c *moveCluster) disseminate(t *testing.T) {
	t.Helper()
	for i, h := range c.hosts {
		require.NoError(t, h.factory.HaltNonHosted(t.Context(), func(req *actorsapi.LookupActorRequest) bool {
			return c.ownerOf(req.ActorID) == i
		}))
	}
}

// activityWait is an activity waiter registered on one host.
type activityWait struct {
	results chan string
	errs    chan error
	dereg   func()
}

func (c *moveCluster) waitActivity(t *testing.T, host int, instanceID string) *activityWait {
	t.Helper()
	w := &activityWait{
		results: make(chan string, 8),
		errs:    make(chan error, 8),
	}
	w.dereg = c.hosts[host].be.OnActivityCompletion(&protos.ActivityRequest{
		WorkflowInstance: &protos.WorkflowInstance{InstanceId: instanceID},
		TaskId:           0,
	}, func(r *protos.ActivityResponse, err error) {
		if err != nil {
			w.errs <- err
			return
		}
		w.results <- r.GetResult().GetValue()
	})
	t.Cleanup(w.dereg)
	return w
}

func (c *moveCluster) complete(t *testing.T, ctx context.Context, host int, instanceID, result string) {
	t.Helper()
	require.NoError(t, c.hosts[host].be.CompleteActivityTask(ctx, &protos.ActivityResponse{
		InstanceId: instanceID,
		TaskId:     0,
		Result:     wrapperspb.String(result),
	}))
}

func (w *activityWait) requireResult(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-w.results:
		assert.Equal(t, want, got)
	case err := <-w.errs:
		require.Failf(t, "the wait settled with an error", "%v", err)
	case <-time.After(10 * time.Second):
		require.Fail(t, "the result did not reach the waiter after its executor key moved")
	}
}

// Test_activityWaitAcrossKeyMoves: daprd 0 dispatched an activity and waits
// for it in its pending map, because its executor key was local. Placement
// then gives the key to other daprds while the activity runs. Whichever
// daprd the worker sends the result to, daprd 0 must get it, and must not
// fail the activity (which would run it again).
func Test_activityWaitAcrossKeyMoves(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second*30)
	t.Cleanup(cancel)

	t.Run("result forwarded to the new owner before the watch opens", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 3)
		key := common.ActivityActorID("m1", 0)
		w := c.waitActivity(t, 0, "m1")

		// The table changes, and the result reaches daprd 2 before daprd 0
		// learns of the move. It parks on the new owner, and its report is
		// answered once the waiter took it.
		c.move(key, 1)
		done := reportAsync(ctx, c.hosts[2].be, &protos.ActivityResponse{
			InstanceId: "m1",
			Result:     wrapperspb.String("ok"),
		})
		require.Eventually(t, func() bool { return c.hosts[1].factory.Exists(key) },
			5*time.Second, 10*time.Millisecond, "the result must be kept on the new owner")
		select {
		case <-w.results:
			require.Fail(t, "the result cannot reach the waiter before the move is disseminated")
		case err := <-done:
			require.Failf(t, "the report was answered before a waiter took its result", "%v", err)
		case <-time.After(100 * time.Millisecond):
		}

		c.disseminate(t)
		w.requireResult(t, "ok")
		require.NoError(t, <-done)
	})

	t.Run("result forwarded to the new owner after the watch opens", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 3)
		key := common.ActivityActorID("m2", 0)
		w := c.waitActivity(t, 0, "m2")

		c.move(key, 1)
		c.disseminate(t)
		require.Eventually(t, func() bool { return c.hosts[1].factory.Exists(key) },
			5*time.Second, 10*time.Millisecond, "the waiter must watch the new owner")

		c.complete(t, ctx, 2, "m2", "ok")
		w.requireResult(t, "ok")
	})

	t.Run("result sent to the new owner", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 2)
		key := common.ActivityActorID("m7", 0)
		w := c.waitActivity(t, 0, "m7")

		c.move(key, 1)
		c.disseminate(t)
		c.complete(t, ctx, 1, "m7", "ok")
		w.requireResult(t, "ok")
	})

	t.Run("result sent to the waiting daprd after the move", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 2)
		key := common.ActivityActorID("m3", 0)
		w := c.waitActivity(t, 0, "m3")

		c.move(key, 1)
		c.disseminate(t)

		// The waiter stays registered on daprd 0, so a result that reaches
		// daprd 0 is delivered there without a forward.
		c.complete(t, ctx, 0, "m3", "ok")
		w.requireResult(t, "ok")
	})

	t.Run("key moves more than once", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 4)
		key := common.ActivityActorID("m4", 0)
		w := c.waitActivity(t, 0, "m4")

		c.move(key, 1)
		c.disseminate(t)
		require.Eventually(t, func() bool { return c.hosts[1].factory.Exists(key) },
			5*time.Second, 10*time.Millisecond, "the waiter must watch the first new owner")

		// The second move halts the executor actor on daprd 1, which ends
		// the watch stream. The waiter must watch daprd 2 next.
		c.move(key, 2)
		c.disseminate(t)
		require.Eventually(t, func() bool { return c.hosts[2].factory.Exists(key) },
			5*time.Second, 10*time.Millisecond, "the waiter must watch the newest owner")
		assert.False(t, c.hosts[1].factory.Exists(key), "the old owner must not keep an executor actor")

		c.complete(t, ctx, 3, "m4", "ok")
		w.requireResult(t, "ok")
		select {
		case err := <-w.errs:
			require.Failf(t, "a second move must not fail the wait", "%v", err)
		default:
		}
	})

	t.Run("key moves back to the waiting daprd", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 3)
		key := common.ActivityActorID("m5", 0)
		w := c.waitActivity(t, 0, "m5")

		c.move(key, 1)
		c.disseminate(t)
		require.Eventually(t, func() bool { return c.hosts[1].factory.Exists(key) },
			5*time.Second, 10*time.Millisecond)

		c.move(key, 0)
		c.disseminate(t)

		// The watch on daprd 1 ended and is not opened again while the key
		// is local: a result forwarded to daprd 0 reaches the pending map.
		require.Eventually(t, func() bool { return !c.hosts[1].factory.Exists(key) },
			5*time.Second, 10*time.Millisecond)
		c.complete(t, ctx, 2, "m5", "ok")
		w.requireResult(t, "ok")
		select {
		case err := <-w.errs:
			require.Failf(t, "a move back must not fail the wait", "%v", err)
		default:
		}
	})

	t.Run("waiting daprd stops", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 3)
		key := common.ActivityActorID("m6", 0)
		w := c.waitActivity(t, 0, "m6")

		c.move(key, 1)
		c.disseminate(t)
		require.Eventually(t, func() bool { return c.hosts[1].factory.Exists(key) },
			5*time.Second, 10*time.Millisecond)

		// The engine deregisters the wait when daprd 0 stops. The watch
		// stream must end with it, and the executor actor on daprd 1 must
		// deactivate.
		w.dereg()
		require.Eventually(t, func() bool { return !c.hosts[1].factory.Exists(key) },
			5*time.Second, 10*time.Millisecond, "the watch must end when the wait is deregistered")

		// A later move must not start a watch for a deregistered wait.
		c.move(key, 2)
		c.disseminate(t)
		time.Sleep(200 * time.Millisecond)
		assert.False(t, c.hosts[2].factory.Exists(key))

		// The task's retry on the key's owner registers its own wait there
		// and gets its own result.
		retry := c.waitActivity(t, 2, "m6")
		c.complete(t, ctx, 1, "m6", "retried")
		retry.requireResult(t, "retried")
		select {
		case <-w.results:
			require.Fail(t, "a deregistered wait must not get a result")
		default:
		}
	})

	t.Run("workflow waiters do not follow", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 2)

		dereg := c.hosts[0].be.OnWorkflowTaskCompletion(&protos.WorkflowRequest{InstanceId: "w1"},
			func(*protos.WorkflowResponse, error) {})
		t.Cleanup(dereg)

		c.move("w1", 1)
		c.disseminate(t)
		time.Sleep(200 * time.Millisecond)
		assert.False(t, c.hosts[1].factory.Exists("w1"),
			"a workflow turn is cancelled by the placement drain, so its waiter must not watch the new owner")
	})
}

// Test_activityWaitRegisteredDuringMove covers a waiter whose registration
// lookup is held back by a placement dissemination that moves its key. The
// move is reported to the waiter's registration before the lookup answers.
func Test_activityWaitRegisteredDuringMove(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)

	// gate holds back host 0's first lookup of key, the waiter's
	// registration lookup, until release is closed. It then answers from
	// the table as it was when the lookup was made, or as it is now.
	gate := func(c *moveCluster, fromOldTable bool) (entered, release chan struct{}) {
		entered, release = make(chan struct{}), make(chan struct{})
		var once sync.Once
		c.mu.Lock()
		c.lookup = func(host int, gotID string) bool {
			if host == 0 && gotID == key {
				first := false
				once.Do(func() { first = true })
				if first {
					local := c.ownerOf(gotID) == host
					close(entered)
					<-release
					if fromOldTable {
						return local
					}
				}
			}
			return c.ownerOf(gotID) == host
		}
		c.mu.Unlock()
		return entered, release
	}
	waitEntered := func(t *testing.T, entered chan struct{}) {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			require.Fail(t, "the waiter made no registration lookup")
		}
	}
	waitRegistered := func(t *testing.T, waited chan *activityWait) *activityWait {
		t.Helper()
		select {
		case w := <-waited:
			return w
		case <-time.After(10 * time.Second):
			require.Fail(t, "the registration did not return once its lookup answered")
			return nil
		}
	}

	t.Run("lookup finds the key moved: only the watch fallback watches", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 2)
		entered, release := gate(c, false)

		waited := make(chan *activityWait, 1)
		go func() { waited <- c.waitActivity(t, 0, id) }()
		waitEntered(t, entered)

		c.move(key, 1)
		c.disseminate(t)
		assert.Never(t, func() bool { return c.watches.Load() > 0 }, 300*time.Millisecond, 10*time.Millisecond,
			"nothing may watch before the registration lookup answers")

		close(release)
		w := waitRegistered(t, waited)
		require.Eventually(t, func() bool { return c.watches.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
		assert.Never(t, func() bool { return c.watches.Load() > 1 }, 300*time.Millisecond, 10*time.Millisecond,
			"a follower must not watch next to the watch fallback")

		c.complete(t, t.Context(), 1, id, "done")
		w.requireResult(t, "done")
	})

	t.Run("lookup answers from the table before the move: the follower watches", func(t *testing.T) {
		t.Parallel()
		c := newMoveCluster(t, 2)
		entered, release := gate(c, true)

		waited := make(chan *activityWait, 1)
		go func() { waited <- c.waitActivity(t, 0, id) }()
		waitEntered(t, entered)

		c.move(key, 1)
		c.disseminate(t)
		close(release)
		w := waitRegistered(t, waited)

		require.Eventually(t, func() bool { return c.watches.Load() > 0 }, 5*time.Second, 10*time.Millisecond,
			"the move reported before the lookup answered must start the follower")
		c.complete(t, t.Context(), 1, id, "done")
		w.requireResult(t, "done")
	})
}

func Test_workflowOfActivityKey(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "wf", workflowOfActivityKey(common.ActivityActorID("wf", 3)))
	assert.Equal(t, "a::b", workflowOfActivityKey(common.ActivityActorID("a::b", 12)))
}

// Test_activityWaitSurvivesBrokenWatchDelivery: the executor actor at the
// key's new owner sends the completion to the waiting daprd's watch stream,
// and the stream breaks before the waiter reads it. The waiter must still
// get the completion.
func Test_activityWaitSurvivesBrokenWatchDelivery(t *testing.T) {
	t.Parallel()

	const id = "wf"
	key := common.ActivityActorID(id, 0)
	c := newMoveCluster(t, 2)
	w := c.waitActivity(t, 0, id)

	c.breaks.Store(1)
	c.move(key, 1)
	c.disseminate(t)
	c.complete(t, t.Context(), 1, id, "done")
	w.requireResult(t, "done")
}
