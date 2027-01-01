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

package activity

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/activity/claim"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/activity/inflight"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/detached"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/signing"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

// recordStore backs the state fake with an in-memory execution-claim record
// table keyed by activity actor ID, with first-write-wins ETag semantics so
// the conditional deletes in claim are exercised for real.
type recordStore struct {
	lock sync.Mutex
	data map[string][]byte
	etag map[string]int
	// upserts counts every record write, so tests can observe how many
	// guards wrote without reaching into the guard bookkeeping.
	upserts map[string]int
}

func newRecordStore() *recordStore {
	return &recordStore{
		data:    make(map[string][]byte),
		etag:    make(map[string]int),
		upserts: make(map[string]int),
	}
}

func (s *recordStore) fake() *statefake.Fake {
	return statefake.New().
		WithGetFn(func(_ context.Context, req *actorsapi.GetStateRequest, _ bool) (*actorsapi.StateResponse, error) {
			s.lock.Lock()
			defer s.lock.Unlock()
			b, ok := s.data[req.ActorID]
			if !ok {
				return &actorsapi.StateResponse{}, nil
			}
			etag := strconv.Itoa(s.etag[req.ActorID])
			return &actorsapi.StateResponse{Data: b, ETag: &etag}, nil
		}).
		WithTransactionalStateOperationFn(func(_ context.Context, _ bool, req *actorsapi.TransactionalRequest, _ bool) error {
			s.lock.Lock()
			defer s.lock.Unlock()
			for _, op := range req.Operations {
				switch r := op.Request.(type) {
				case actorsapi.TransactionalUpsert:
					b, err := json.Marshal(r.Value)
					if err != nil {
						return err
					}
					s.data[req.ActorID] = b
					s.etag[req.ActorID]++
					s.upserts[req.ActorID]++
				case actorsapi.TransactionalDelete:
					if r.ETag != nil && *r.ETag != strconv.Itoa(s.etag[req.ActorID]) {
						return errors.New("etag mismatch")
					}
					delete(s.data, req.ActorID)
				}
			}
			return nil
		})
}

func (s *recordStore) get(t *testing.T, actorID string) (*claim.Record, bool) {
	t.Helper()
	s.lock.Lock()
	defer s.lock.Unlock()
	b, ok := s.data[actorID]
	if !ok {
		return nil, false
	}
	var rec claim.Record
	require.NoError(t, json.Unmarshal(b, &rec))
	return &rec, true
}

func (s *recordStore) upsertCount(actorID string) int {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.upserts[actorID]
}

func (s *recordStore) set(t *testing.T, actorID string, rec claim.Record) {
	t.Helper()
	b, err := json.Marshal(rec)
	require.NoError(t, err)
	s.lock.Lock()
	defer s.lock.Unlock()
	s.data[actorID] = b
	s.etag[actorID]++
}

// checkUntil polls Check every 75ms until it returns want: a single sleep
// between reads races the 2x observation prune window on slow runners.
func checkUntil(t *testing.T, g *claim.Guards, actorID, key string, want claim.Outcome, msgAndArgs ...any) {
	t.Helper()
	assert.EventuallyWithT(t, func(col *assert.CollectT) {
		outcome, err := g.Check(t.Context(), actorID, key)
		if assert.NoError(col, err) {
			assert.Equal(col, want, outcome)
		}
	}, time.Second*5, time.Millisecond*75, msgAndArgs...)
}

func newClaimHarness(t *testing.T) (*factory, *recordStore, chan *backend.ActivityWorkItem) {
	t.Helper()
	store := newRecordStore()
	scheduled := make(chan *backend.ActivityWorkItem, 2)
	driveCtx, driveCancel := context.WithCancel(t.Context())
	det := detached.New(t.Context())
	f := &factory{
		drives:            detached.New(driveCtx),
		driveCancel:       driveCancel,
		inflight:          new(inflight.Map),
		appID:             "testapp",
		actorType:         "dapr.internal.default.testapp.activity",
		workflowActorType: "dapr.internal.default.testapp.workflow",
		router:            routerfake.New(),
		reminders:         &stubScheduler{},
		state: statefake.New().WithGetFn(func(context.Context, *actorsapi.GetStateRequest, bool) (*actorsapi.StateResponse, error) {
			return &actorsapi.StateResponse{Data: []byte("metadata")}, nil
		}),
		signing:         &signing.Signing{Namespace: "default"},
		fastPath:        true,
		rootCtx:         t.Context(),
		detached:        det,
		publishGrace:    newPublishGrace(det.Context(), time.Minute),
		staleClaimAfter: time.Hour,
		claims: claim.New(claim.Options{
			ActorType:      "dapr.internal.default.testapp.activity",
			State:          store.fake(),
			HeartbeatEvery: time.Millisecond * 10,
			Retention:      time.Millisecond * 50,
			StaleAfter:     time.Hour,
		}),
		scheduler: func(_ context.Context, wi *backend.ActivityWorkItem) error {
			scheduled <- wi
			return nil
		},
	}
	return f, store, scheduled
}

func haltNothingHosted(t *testing.T, f *factory) {
	t.Helper()
	require.NoError(t, f.HaltNonHosted(t.Context(), func(*actorsapi.LookupActorRequest) bool {
		return false
	}))
}

// Test_claimGuard_lifecycle: written on churn halt, heartbeat advances,
// Completed on clean finish, deleted after retention or on error.
func Test_claimGuard_lifecycle(t *testing.T) {
	t.Parallel()

	const actorID = "wf::3::0"
	key := inflight.KeyPrefix(actorID) + "gen1"

	t.Run("churn halt writes, heartbeats, completes and deletes the record", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		// The Completed record is readable only for Retention before the
		// guard deletes it, and this test asserts that state. The harness
		// default of 50ms is narrower than a loaded runner can schedule
		// this goroutine, which observes a record that is already deleted
		// and can then never satisfy the condition.
		f.claims = claim.New(claim.Options{
			ActorType:      f.actorType,
			State:          store.fake(),
			HeartbeatEvery: time.Millisecond * 10,
			Retention:      time.Second,
			StaleAfter:     time.Hour,
		})

		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		f.GetOrCreate(actorID)
		haltNothingHosted(t, f)

		rec, ok := store.get(t, actorID)
		require.True(t, ok, "the record must be durable before the churn halt returns (pre-unlock)")
		assert.Equal(t, key, rec.TaskKey)
		assert.False(t, rec.Completed)
		hb1 := rec.HeartbeatMs

		require.EventuallyWithT(t, func(c *assert.CollectT) {
			rec, ok := store.get(t, actorID)
			if assert.True(c, ok) {
				assert.Greater(c, rec.HeartbeatMs, hb1, "the heartbeat must advance every period")
			}
		}, time.Second*5, time.Millisecond*5)

		call.Finish(nil)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			rec, ok := store.get(t, actorID)
			if assert.True(c, ok, "the record must be marked Completed before deletion") {
				assert.True(c, rec.Completed)
			}
		}, time.Second*5, time.Millisecond*5)

		require.Eventually(t, func() bool {
			_, ok := store.get(t, actorID)
			return !ok
		}, time.Second*5, time.Millisecond*5, "the completed record must self-delete after retention")
	})

	t.Run("execution error deletes the record without completing it", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)

		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		f.GetOrCreate(actorID)
		haltNothingHosted(t, f)

		require.Eventually(t, func() bool {
			_, ok := store.get(t, actorID)
			return ok
		}, time.Second*5, time.Millisecond*5)

		call.Finish(errors.New("app crashed"))
		require.Eventually(t, func() bool {
			_, ok := store.get(t, actorID)
			return !ok
		}, time.Second*5, time.Millisecond*5, "a failed execution must delete the record so the new owner re-executes")

		rec, ok := store.get(t, actorID)
		assert.False(t, ok, "no Completed marker may survive an execution error: %+v", rec)
	})

	t.Run("halt-all spawns no guard", func(t *testing.T) {
		// HaltAll is disconnection or shutdown; a record there would only
		// stall the next owner.
		t.Parallel()
		f, store, _ := newClaimHarness(t)

		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		f.GetOrCreate(actorID)
		require.NoError(t, f.HaltAll(t.Context()))

		// Spawn writes its record synchronously inside the halt, so no record
		// once the halt has returned means no guard was started.
		assert.Zero(t, store.upsertCount(actorID))
		_, ok := store.get(t, actorID)
		assert.False(t, ok)
		call.Finish(nil)
	})

	t.Run("shutdown deletes the record best effort", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		rootCtx, rootCancel := context.WithCancel(t.Context())
		f.rootCtx = rootCtx
		f.detached = detached.New(rootCtx)

		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		f.GetOrCreate(actorID)
		haltNothingHosted(t, f)

		require.Eventually(t, func() bool {
			_, ok := store.get(t, actorID)
			return ok
		}, time.Second*5, time.Millisecond*5)

		rootCancel()
		require.Eventually(t, func() bool {
			_, ok := store.get(t, actorID)
			return !ok
		}, time.Second*5, time.Millisecond*5, "a guard stopped by shutdown must not leave a record stalling the new owner")
		call.Finish(nil)
	})

	t.Run("no guard for a settled claim", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)

		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		call.Finish(nil)
		f.GetOrCreate(actorID)
		haltNothingHosted(t, f)

		assert.Zero(t, store.upsertCount(actorID))
		_, ok := store.get(t, actorID)
		assert.False(t, ok, "a settled claim needs no guard: its outcome is already delivered")
	})

	t.Run("no guard without a claim", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)

		f.GetOrCreate(actorID)
		haltNothingHosted(t, f)

		assert.Zero(t, store.upsertCount(actorID))
		_, ok := store.get(t, actorID)
		assert.False(t, ok)
	})

	t.Run("no guard when the fast path is disabled", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		f.fastPath = false

		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		f.GetOrCreate(actorID)
		haltNothingHosted(t, f)

		assert.Zero(t, store.upsertCount(actorID))
		_, ok := store.get(t, actorID)
		assert.False(t, ok)
		call.Finish(nil)
	})

	t.Run("only the moved actors' claims are guarded", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)

		// The hosted actor's ID extends the moved one's, so a prefix match
		// on the bare ID would wrongly pair its claim with the moved actor.
		const hostedID = actorID + "::2::0"
		hostedKey := inflight.KeyPrefix(hostedID) + "gen1"
		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		hostedCall, owner := f.inflight.Acquire(hostedKey)
		require.True(t, owner)
		f.GetOrCreate(actorID)
		f.GetOrCreate(hostedID)
		require.NoError(t, f.HaltNonHosted(t.Context(), func(r *actorsapi.LookupActorRequest) bool {
			return r.ActorID == hostedID
		}))

		rec, ok := store.get(t, actorID)
		require.True(t, ok)
		assert.Equal(t, key, rec.TaskKey)
		assert.Zero(t, store.upsertCount(hostedID), "an actor still hosted here keeps executing without a guard")
		_, ok = store.get(t, hostedID)
		assert.False(t, ok)
		call.Finish(nil)
		hostedCall.Finish(nil)
	})

	t.Run("retention delete spares a newer generation's record", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		f.claims = claim.New(claim.Options{
			ActorType:      f.actorType,
			State:          store.fake(),
			HeartbeatEvery: time.Millisecond * 10,
			// Long enough to overwrite the row before the delete leg runs.
			Retention:  time.Second,
			StaleAfter: time.Hour,
		})

		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		f.GetOrCreate(actorID)
		haltNothingHosted(t, f)

		call.Finish(nil)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			rec, ok := store.get(t, actorID)
			if assert.True(c, ok) {
				assert.True(c, rec.Completed)
			}
		}, time.Second*5, time.Millisecond*5)

		// A newer scheduling generation of the same actor takes the row
		// while the old guard sits out its retention.
		store.set(t, actorID, claim.Record{TaskKey: inflight.KeyPrefix(actorID) + "gen2", HeartbeatMs: time.Now().UnixMilli()})

		// Watch across the old guard's whole retention window: its delete
		// leg must never land on the newer generation's row.
		assert.Never(t, func() bool {
			rec, ok := store.get(t, actorID)
			return !ok || rec.TaskKey != inflight.KeyPrefix(actorID)+"gen2"
		}, time.Second*2, time.Millisecond*25,
			"the old guard's retention delete must not destroy the newer generation's live claim")
	})

	t.Run("repeated halts spawn a single guard per task key", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		// A heartbeat beyond the test window leaves exactly one record write
		// per guard, the synchronous one Spawn performs, so counting writes
		// counts guards.
		f.claims = claim.New(claim.Options{
			ActorType:      f.actorType,
			State:          store.fake(),
			HeartbeatEvery: time.Hour,
			Retention:      time.Millisecond * 50,
			StaleAfter:     time.Hour,
		})

		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		f.GetOrCreate(actorID)
		haltNothingHosted(t, f)
		f.GetOrCreate(actorID)
		haltNothingHosted(t, f)

		assert.Equal(t, 1, store.upsertCount(actorID),
			"the second halt must join the running guard, not write and heartbeat a second record")

		// That one guard still owns the settle: it marks the record Completed
		// (the second write) and deletes it after retention.
		call.Finish(nil)
		require.Eventually(t, func() bool {
			_, ok := store.get(t, actorID)
			return !ok
		}, time.Second*5, time.Millisecond*5)
		assert.Equal(t, 2, store.upsertCount(actorID))
	})
}

func Test_checkClaimRecord(t *testing.T) {
	t.Parallel()

	const actorID = "wf::3::0"
	key := inflight.KeyPrefix(actorID) + "gen1"

	t.Run("missing record proceeds", func(t *testing.T) {
		t.Parallel()
		f, _, _ := newClaimHarness(t)
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Proceed, outcome)
	})

	t.Run("record for another scheduling proceeds", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: inflight.KeyPrefix(actorID) + "gen0", HeartbeatMs: time.Now().UnixMilli()})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Proceed, outcome)
	})

	t.Run("live heartbeat defers", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().UnixMilli()})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Defer, outcome)
	})

	t.Run("completed acks", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().Add(-time.Hour).UnixMilli(), Completed: true})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Completed, outcome)
	})

	t.Run("stale record from another scheduling is reaped on read", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		f.claims = claim.New(claim.Options{
			ActorType:  f.actorType,
			State:      store.fake(),
			StaleAfter: time.Millisecond * 50,
		})
		store.set(t, actorID, claim.Record{TaskKey: inflight.KeyPrefix(actorID) + "oldrun", HeartbeatMs: time.Now().Add(-time.Second).UnixMilli()})
		// First sighting only opens the observation window; the other
		// scheduling's record does not block this taskKey.
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Proceed, outcome)
		_, ok := store.get(t, actorID)
		assert.True(t, ok, "the record cannot read dead on a single observation")

		assert.EventuallyWithT(t, func(col *assert.CollectT) {
			outcome, err := f.claims.Check(t.Context(), actorID, key)
			if assert.NoError(col, err) {
				assert.Equal(col, claim.Proceed, outcome)
			}
			_, ok := store.get(t, actorID)
			assert.False(col, ok, "a dead old-run record must not leak")
		}, time.Second*5, time.Millisecond*75)
	})

	t.Run("live record from another scheduling is ignored but kept", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: inflight.KeyPrefix(actorID) + "otherrun", HeartbeatMs: time.Now().UnixMilli()})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Proceed, outcome)
		_, ok := store.get(t, actorID)
		assert.True(t, ok, "a live record may guard a newer generation and must not be deleted")
	})

	t.Run("stale heartbeat proceeds and deletes the record", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		f.claims = claim.New(claim.Options{
			ActorType:  f.actorType,
			State:      store.fake(),
			StaleAfter: time.Millisecond * 50,
		})
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().Add(-time.Second).UnixMilli()})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Defer, outcome, "a single observation cannot read stale")

		assert.EventuallyWithT(t, func(col *assert.CollectT) {
			outcome, err := f.claims.Check(t.Context(), actorID, key)
			if assert.NoError(col, err) {
				assert.Equal(col, claim.Proceed, outcome)
			}
			_, ok := store.get(t, actorID)
			assert.False(col, ok, "a stale record is dead weight and must be reclaimed")
		}, time.Second*5, time.Millisecond*75)
	})

	t.Run("skewed past heartbeat is not insta-reclaimed", func(t *testing.T) {
		// The writer's clock ran far behind: the raw timestamp is over the
		// grace on arrival, but only reader-side observation may declare it
		// dead. A frozen value still reclaims after the grace.
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		f.claims = claim.New(claim.Options{
			ActorType:  f.actorType,
			State:      store.fake(),
			StaleAfter: time.Millisecond * 50,
		})
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().Add(-time.Hour).UnixMilli()})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Defer, outcome, "cross-host clock skew must not reclaim a live execution")

		checkUntil(t, f.claims, actorID, key, claim.Proceed, "a value frozen past the grace is dead regardless of skew")
	})

	t.Run("skewed future heartbeat defers and later reclaims", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		f.claims = claim.New(claim.Options{
			ActorType:  f.actorType,
			State:      store.fake(),
			StaleAfter: time.Millisecond * 50,
		})
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().Add(time.Hour).UnixMilli()})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Defer, outcome)

		checkUntil(t, f.claims, actorID, key, claim.Proceed, "a frozen future timestamp must not shield a dead guard forever")
	})

	t.Run("heartbeat change resets the observation window", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		f.claims = claim.New(claim.Options{
			ActorType:  f.actorType,
			State:      store.fake(),
			StaleAfter: time.Millisecond * 50,
		})
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: 1})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Defer, outcome)

		time.Sleep(time.Millisecond * 75)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: 2})
		outcome, err = f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Defer, outcome, "a changed heartbeat proves the guard lives; the window must restart")

		checkUntil(t, f.claims, actorID, key, claim.Proceed)
	})

	t.Run("failed reclaim delete defers instead of proceeding", func(t *testing.T) {
		// A heartbeat landing between the stale read and the conditional
		// delete fails the delete: the arrival must defer, not duplicate the
		// revived execution.
		t.Parallel()
		f, _, _ := newClaimHarness(t)
		b, err := json.Marshal(claim.Record{TaskKey: key, HeartbeatMs: time.Now().Add(-time.Second).UnixMilli()})
		require.NoError(t, err)
		etag := "1"
		f.claims = claim.New(claim.Options{
			ActorType: f.actorType,
			State: statefake.New().
				WithGetFn(func(context.Context, *actorsapi.GetStateRequest, bool) (*actorsapi.StateResponse, error) {
					return &actorsapi.StateResponse{Data: b, ETag: &etag}, nil
				}).
				WithTransactionalStateOperationFn(func(context.Context, bool, *actorsapi.TransactionalRequest, bool) error {
					return errors.New("etag mismatch")
				}),
			StaleAfter: time.Millisecond * 50,
		})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Defer, outcome)

		time.Sleep(time.Millisecond * 75)
		outcome, err = f.claims.Check(t.Context(), actorID, key)
		require.NoError(t, err)
		assert.Equal(t, claim.Defer, outcome)
	})

	t.Run("read error surfaces", func(t *testing.T) {
		t.Parallel()
		f, _, _ := newClaimHarness(t)
		f.claims = claim.New(claim.Options{
			ActorType: f.actorType,
			State: statefake.New().WithGetFn(func(context.Context, *actorsapi.GetStateRequest, bool) (*actorsapi.StateResponse, error) {
				return nil, errors.New("store down")
			}),
		})
		outcome, err := f.claims.Check(t.Context(), actorID, key)
		require.Error(t, err)
		assert.Equal(t, claim.Defer, outcome)
	})
}

// Test_executeActivity_purgedWorkflow: a scheduler-fired arrival for a
// purged workflow of this app acks without running the activity.
func Test_executeActivity_purgedWorkflow(t *testing.T) {
	t.Parallel()

	row := &actorsapi.StateResponse{Data: []byte("metadata")}
	empty := &actorsapi.StateResponse{}

	for name, tc := range map[string]struct {
		// One per metadata read, the last repeating. nil: the read fails.
		reads       []*actorsapi.StateResponse
		sourceApp   string
		skipRetries bool
		// young: the task was scheduled within purgeConfirmWindow.
		young   bool
		runs    bool
		retried bool
	}{
		"live workflow runs":                     {reads: []*actorsapi.StateResponse{row}, runs: true},
		"purged workflow is dropped":             {reads: []*actorsapi.StateResponse{empty}},
		"purged workflow of this app is dropped": {reads: []*actorsapi.StateResponse{empty}, sourceApp: "testapp"},
		"lagging read of a live workflow runs":   {reads: []*actorsapi.StateResponse{empty, row}, runs: true},
		"failed read is retried":                 {reads: []*actorsapi.StateResponse{nil}, retried: true},
		"missing row of a young task is retried": {reads: []*actorsapi.StateResponse{empty}, young: true, retried: true},
		"lagging reads of a young task then run": {reads: []*actorsapi.StateResponse{empty, empty, row}, young: true, runs: true},
		"workflow of another app runs":           {reads: []*actorsapi.StateResponse{empty}, sourceApp: "otherapp", runs: true},
		"local drive of a purged workflow runs":  {reads: []*actorsapi.StateResponse{empty}, skipRetries: true, runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, scheduled := newClaimHarness(t)
			// The result publish of a routed activity resolves its workflow
			// actor type through the builder.
			f.actorTypeBuilder = common.NewActorTypeBuilder("default")
			var n atomic.Int32
			f.state = statefake.New().WithGetFn(func(context.Context, *actorsapi.GetStateRequest, bool) (*actorsapi.StateResponse, error) {
				if res := tc.reads[min(int(n.Add(1)), len(tc.reads))-1]; res != nil {
					return res, nil
				}
				return nil, errors.New("state store unavailable")
			})
			invocation := testInvocation()
			invocation.HistoryEvent.Router = &protos.TaskRouter{SourceAppID: tc.sourceApp}
			reminder := testReminder()
			reminder.SkipRetries = tc.skipRetries

			if tc.young {
				invocation.HistoryEvent.Timestamp = timestamppb.Now()
			}

			a := f.GetOrCreate("wf::3::0").(*activity)
			errCh := make(chan error, 1)
			// Retried as the scheduler retries a recoverable failure.
			go func() {
				err := a.executeActivity(t.Context(), reminder, invocation)
				for tc.runs && wferrors.IsRecoverable(err) {
					err = a.executeActivity(t.Context(), reminder, invocation)
				}
				errCh <- err
			}()
			if tc.runs {
				completeWorkItem(t, recvWorkItem(t, scheduled))
				return
			}
			select {
			case err := <-errCh:
				if tc.retried {
					require.Error(t, err)
					assert.True(t, wferrors.IsRecoverable(err), "a failed read must be retried, not failed terminally")
				} else {
					require.NoError(t, err)
				}
			case <-scheduled:
				t.Fatal("the activity must not run")
			case <-time.After(time.Second * 5):
				t.Fatal("timed out waiting for the arrival to return")
			}
		})
	}
}

// Test_executeActivity_recoveryGate: live defers, completed acks, stale
// executes.
func Test_executeActivity_recoveryGate(t *testing.T) {
	t.Parallel()

	const actorID = "wf::3::0"
	key := inflight.Key(actorID, testInvocation().GetHistoryEvent())

	t.Run("live record defers with a recoverable error", func(t *testing.T) {
		t.Parallel()
		f, store, scheduled := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().UnixMilli()})

		a := f.GetOrCreate(actorID).(*activity)
		err := a.executeActivity(t.Context(), testReminder(), testInvocation())
		require.ErrorIs(t, err, claim.ErrHeldElsewhere)
		assert.True(t, wferrors.IsRecoverable(err), "the deferral must be retried, not failed terminally")
		select {
		case <-scheduled:
			t.Fatal("a deferred arrival must not dispatch a WorkItem")
		default:
		}
	})

	t.Run("a follower of a deferred arrival reads the deferral", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().UnixMilli()})

		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		proceed, err := f.GetOrCreate(actorID).(*activity).gate(t.Context(), key, call)
		assert.False(t, proceed)
		require.ErrorIs(t, err, claim.ErrHeldElsewhere)
		require.True(t, call.Settled(), "followers must not stay parked")
		require.ErrorIs(t, call.Err(), claim.ErrHeldElsewhere)
	})

	t.Run("completed record acks success without executing", func(t *testing.T) {
		t.Parallel()
		f, store, scheduled := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().Add(-time.Hour).UnixMilli(), Completed: true})

		a := f.GetOrCreate(actorID).(*activity)
		require.NoError(t, a.executeActivity(t.Context(), testReminder(), testInvocation()))
		select {
		case <-scheduled:
			t.Fatal("a completed execution must not be re-run")
		default:
		}
	})

	t.Run("an arrival after the completed record is gone executes", func(t *testing.T) {
		t.Parallel()
		f, store, scheduled := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().UnixMilli(), Completed: true})

		a := f.GetOrCreate(actorID).(*activity)
		require.NoError(t, a.executeActivity(t.Context(), testReminder(), testInvocation()))
		require.Empty(t, scheduled, "a completed execution must not be re-run")

		store.lock.Lock()
		delete(store.data, actorID)
		store.lock.Unlock()

		errCh := make(chan error, 1)
		go func() { errCh <- a.executeActivity(t.Context(), testReminder(), testInvocation()) }()
		completeWorkItem(t, recvWorkItem(t, scheduled))
		require.NoError(t, <-errCh)
	})

	t.Run("stale record executes as a fresh owner", func(t *testing.T) {
		t.Parallel()
		f, store, scheduled := newClaimHarness(t)
		f.claims = claim.New(claim.Options{
			ActorType:  f.actorType,
			State:      store.fake(),
			StaleAfter: time.Millisecond * 50,
		})
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().Add(-time.Hour).UnixMilli()})

		a := f.GetOrCreate(actorID).(*activity)

		// The first arrival opens the observation window and defers; a
		// later retry observes the frozen value and reclaims. Arrivals are
		// retried in a loop like real recovery arrivals: a single sleep
		// must land between StaleAfter and the 2x prune window, a margin a
		// loaded runner can miss.
		err := a.executeActivity(t.Context(), testReminder(), testInvocation())
		require.ErrorIs(t, err, claim.ErrHeldElsewhere)

		ownerErr := make(chan error, 1)
		go func() {
			for {
				err := a.executeActivity(t.Context(), testReminder(), testInvocation())
				if !errors.Is(err, claim.ErrHeldElsewhere) {
					ownerErr <- err
					return
				}
				select {
				case <-t.Context().Done():
					return
				case <-time.After(time.Millisecond * 75):
				}
			}
		}()

		var wi *backend.ActivityWorkItem
		select {
		case wi = <-scheduled:
		case <-time.After(time.Second * 5):
			t.Fatal("a stale record must not block re-execution")
		}
		wi.Result = &protos.HistoryEvent{
			EventId: -1,
			EventType: &protos.HistoryEvent_TaskCompleted{
				TaskCompleted: &protos.TaskCompletedEvent{TaskScheduledId: 3},
			},
		}
		callback, ok := wi.Properties[todo.CallbackChannelProperty].(chan bool)
		require.True(t, ok)
		callback <- true

		select {
		case err := <-ownerErr:
			require.NoError(t, err)
		case <-time.After(time.Second * 5):
			t.Fatal("timed out waiting for the owner to finish")
		}
	})
}

// redispatch delivers a janitor re-dispatch Execute call to a, the way the
// orchestrator's janitor does (no local-drive certification, so a re-dispatch
// that proceeds creates the durable run-activity reminder). handled reports
// that the gate answered without executing: acked (err nil) or deferred.
func redispatch(t *testing.T, f *factory, a *activity) (handled bool, err error) {
	t.Helper()
	data, merr := proto.Marshal(testInvocation())
	require.NoError(t, merr)
	sched := f.reminders.(*stubScheduler)
	before := len(sched.snapshotCreates())
	_, err = a.handleInvoke(t.Context(), internalsv1pb.
		NewInternalInvokeRequest(todo.ExecuteActivityMethod).
		WithActor(f.actorType, a.actorID).
		WithMetadata(map[string][]string{todo.MetadataActivityJanitorRedispatch: {"true"}}).
		WithData(data))
	return len(sched.snapshotCreates()) == before, err
}

func Test_handleInvoke_janitorRedispatchGate(t *testing.T) {
	t.Parallel()

	const actorID = "wf::3::0"
	key := inflight.Key(actorID, testInvocation().GetHistoryEvent())

	t.Run("local inflight entry acks without arming a drive", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().UnixMilli()})
		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		t.Cleanup(func() { call.Finish(nil) })

		a := f.GetOrCreate(actorID).(*activity)
		handled, err := redispatch(t, f, a)
		require.NoError(t, err)
		assert.True(t, handled, "a local claim owns delivery; the re-dispatch must ack, not spawn a drive that could retry ungated")
	})

	t.Run("settled successful entry acks across a re-registration", func(t *testing.T) {
		// A worker reconnect rebuilds the factory; the cached outcome an old
		// registration's publish left behind must still answer the janitor's
		// re-dispatch, or the completed body runs again.
		t.Parallel()
		old, _, _ := newClaimHarness(t)
		call, owner := old.inflight.Acquire(key)
		require.True(t, owner)
		old.settle(key, call, nil)

		fresh, _, scheduled := newClaimHarness(t)
		fresh.inflight = old.inflight
		a := fresh.GetOrCreate(actorID).(*activity)
		handled, err := redispatch(t, fresh, a)
		require.NoError(t, err)
		assert.True(t, handled, "a cached success is a duplicate re-dispatch; the body must not run again")
		select {
		case <-scheduled:
			t.Fatal("a cached success must not dispatch a WorkItem")
		default:
		}
		cached, ok := fresh.inflight.Peek(key)
		require.True(t, ok)
		assert.Same(t, call, cached, "the re-dispatch must not claim a fresh entry over the cached one")
	})

	t.Run("settled failed entry re-executes", func(t *testing.T) {
		t.Parallel()
		f, _, _ := newClaimHarness(t)
		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		f.settle(key, call, errors.New("publish failed"))

		a := f.GetOrCreate(actorID).(*activity)
		handled, err := redispatch(t, f, a)
		require.NoError(t, err)
		assert.False(t, handled, "a failed outcome releases the entry; recovery must re-run the body")
	})

	t.Run("stranded local entry falls through to the rescue path", func(t *testing.T) {
		t.Parallel()
		f, _, _ := newClaimHarness(t)
		// Stale immediately: unsettled, not held, past the (zeroed) grace.
		f.staleClaimAfter = time.Nanosecond
		f.executionHeld = func(string, int32) bool { return false }
		call, owner := f.inflight.Acquire(key)
		require.True(t, owner)
		t.Cleanup(func() { call.Finish(nil) })
		time.Sleep(time.Millisecond)

		a := f.GetOrCreate(actorID).(*activity)
		handled, err := redispatch(t, f, a)
		require.NoError(t, err)
		assert.False(t, handled,
			"a stranded entry must not ack: acking swallows both the re-dispatch and the escalation (janitor-livelock)")
	})

	t.Run("live record defers", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().UnixMilli()})

		a := f.GetOrCreate(actorID).(*activity)
		handled, err := redispatch(t, f, a)
		assert.True(t, handled)
		require.ErrorIs(t, err, claim.ErrHeldElsewhere)
	})

	t.Run("completed record acks", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: 0, Completed: true})

		a := f.GetOrCreate(actorID).(*activity)
		handled, err := redispatch(t, f, a)
		assert.True(t, handled)
		require.NoError(t, err)
	})

	t.Run("stale completed record is reaped while acking", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		f.claims = claim.New(claim.Options{
			ActorType:  f.actorType,
			State:      store.fake(),
			StaleAfter: time.Millisecond * 50,
		})
		// A restart inside the retention window leaves this row behind; the
		// guard cannot delete it again.
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: 12345, Completed: true})

		a := f.GetOrCreate(actorID).(*activity)

		// First read opens the reader-side observation window and acks.
		handled, err := redispatch(t, f, a)
		assert.True(t, handled)
		require.NoError(t, err)
		_, ok := store.get(t, actorID)
		assert.True(t, ok, "a fresh completed row is retained for in-flight recovery arrivals")

		// Later reads past the grace still ack and reap the row; reads are
		// paced so consecutive observations land inside the prune window.
		assert.EventuallyWithT(t, func(col *assert.CollectT) {
			handled, err = redispatch(t, f, a)
			assert.True(col, handled)
			if assert.NoError(col, err) {
				_, ok := store.get(t, actorID)
				assert.False(col, ok, "a stale completed row must not linger forever")
			}
		}, time.Second*5, time.Millisecond*75)
	})

	t.Run("missing record proceeds", func(t *testing.T) {
		t.Parallel()
		f, _, _ := newClaimHarness(t)

		a := f.GetOrCreate(actorID).(*activity)
		handled, err := redispatch(t, f, a)
		require.NoError(t, err)
		assert.False(t, handled)
	})

	t.Run("not gated without the janitor mark", func(t *testing.T) {
		t.Parallel()
		f, store, _ := newClaimHarness(t)
		store.set(t, actorID, claim.Record{TaskKey: key, HeartbeatMs: time.Now().UnixMilli()})

		data, err := proto.Marshal(testInvocation())
		require.NoError(t, err)
		a := f.GetOrCreate(actorID).(*activity)
		_, err = a.handleInvoke(t.Context(), internalsv1pb.
			NewInternalInvokeRequest(todo.ExecuteActivityMethod).
			WithActor(f.actorType, actorID).
			WithData(data))
		require.NoError(t, err, "an initial dispatch never reads the claim record")
		assert.Len(t, f.reminders.(*stubScheduler).snapshotCreates(), 1)
	})
}

// Test_driveActivity_escalationSuppressedByLiveClaim: a churn-aborted drive
// with a live claim must not plant a reminder on the new owner.
func Test_driveActivity_escalationSuppressedByLiveClaim(t *testing.T) {
	t.Parallel()

	t.Run("live claim suppresses the escalation", func(t *testing.T) {
		t.Parallel()
		h := newDriveHarness(t)
		h.cancelOn1 = true

		key := inflight.Key("wf::3::0", testInvocation().GetHistoryEvent())
		call, owner := h.fact.inflight.Acquire(key)
		require.True(t, owner)
		t.Cleanup(func() { call.Finish(nil) })

		a := h.fact.GetOrCreate("wf::3::0").(*activity)
		name := testActivityName
		require.True(t, a.localDrive(testInvocation(), &name, priority{}))
		h.fact.driveScope().Wait()
		h.fact.detached.Wait()

		assert.Empty(t, h.sched.snapshotCreates(), "a live claim owns delivery; no durable reminder may be planted")
	})

	t.Run("settled claim still escalates", func(t *testing.T) {
		t.Parallel()
		h := newDriveHarness(t)
		h.cancelOn1 = true

		key := inflight.Key("wf::3::0", testInvocation().GetHistoryEvent())
		call, owner := h.fact.inflight.Acquire(key)
		require.True(t, owner)
		call.Finish(errStaleClaimEvicted)

		a := h.fact.GetOrCreate("wf::3::0").(*activity)
		name := testActivityName
		require.True(t, a.localDrive(testInvocation(), &name, priority{}))
		assert.Eventually(t, func() bool {
			return len(h.sched.snapshotCreates()) == 1
		}, time.Second*5, time.Millisecond*10, "without a live claim the durable-reminder escalation must be restored")
		h.fact.driveScope().Wait()
		h.fact.detached.Wait()
	})
}
