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

package executor

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	targeterrors "github.com/dapr/dapr/pkg/actors/targets/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

// The keys of activity task 3 of workflow wf: the format of this build, and
// the format of 1.18.
const (
	twinNewKey    = "wf::3::0"
	twinLegacyKey = "wf/3"
)

// twinTest is an executor factory whose router calls its own actors, as one
// daprd that owns both keys of a task. It records the acknowledgements it
// routed, each once its actor has handled it, and can hold back the forward
// of a twin to the legacy key.
type twinTest struct {
	f       *factory
	mu      sync.Mutex
	acks    map[string][]string
	hold    chan struct{}
	fwdDone chan struct{}
}

func newTwinTest(t *testing.T, holdForward bool) *twinTest {
	t.Helper()

	tt := &twinTest{
		acks:    make(map[string][]string),
		fwdDone: make(chan struct{}),
	}
	if holdForward {
		tt.hold = make(chan struct{})
	}
	routerFake := routerfake.New().
		WithCallFn(func(ctx context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			key := req.GetActor().GetActorId()
			held := tt.hold != nil && isForwarded(req) && key == twinLegacyKey &&
				req.GetMessage().GetMethod() == MethodComplete
			if held {
				defer close(tt.fwdDone)
				select {
				case <-tt.hold:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			res, err := tt.f.GetOrCreate(key).InvokeMethod(ctx, req)
			if err == nil && req.GetMessage().GetMethod() == MethodAck {
				tt.mu.Lock()
				tt.acks[key] = append(tt.acks[key], deliveryOf(req.GetMetadata()))
				tt.mu.Unlock()
			}
			return res, err
		})
	actorsFake := actorsfake.New().
		WithRouter(func(context.Context) (router.Interface, error) {
			return routerFake, nil
		})

	f, err := New(t.Context(), Options{
		Actors:    actorsFake,
		ActorType: haltTestActorType,
		Pending:   pending.New(),
	})
	require.NoError(t, err)
	tt.f = f.(*factory)
	return tt
}

func (tt *twinTest) complete(t *testing.T, key string, data []byte) {
	t.Helper()
	_, err := tt.f.GetOrCreate(key).InvokeMethod(t.Context(),
		internalsv1pb.NewInternalInvokeRequest(MethodComplete).
			WithActor(haltTestActorType, key).
			WithData(data).
			WithContentType(invokev1.ProtobufContentType).
			WithMetadata(map[string][]string{MetadataTaskType: {TaskTypeActivity}}))
	require.NoError(t, err)
}

func (tt *twinTest) claim(t *testing.T, key string) []byte {
	t.Helper()
	res, err := tt.f.GetOrCreate(key).InvokeMethod(t.Context(), claimReq(TaskTypeActivity))
	require.NoError(t, err)
	return res.GetMessage().GetData().GetValue()
}

// parked returns the delivery ID of the completion parked on the actor of
// key, or "" when there is none.
func (tt *twinTest) parked(key string) string {
	a, ok := tt.f.table.Load(key)
	if !ok {
		return ""
	}
	e := a.(*executor)
	e.mu.Lock()
	defer e.mu.Unlock()
	select {
	case d := <-e.completeCh:
		e.completeCh <- d
		return deliveryOf(d.GetHeaders())
	default:
		return ""
	}
}

func (tt *twinTest) active(key string) bool {
	_, ok := tt.f.table.Load(key)
	return ok
}

func (tt *twinTest) acksTo(key string) []string {
	tt.mu.Lock()
	defer tt.mu.Unlock()
	return slices.Clone(tt.acks[key])
}

// watch runs one watch stream on the actor of key with the given metadata
// and returns what it was served. A 1.18 waiter announces neither its task
// type nor acknowledgements.
func (tt *twinTest) watch(t *testing.T, key string, md map[string][]string) served {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for {
		var got served
		err := tt.f.GetOrCreate(key).InvokeStream(ctx,
			internalsv1pb.NewInternalInvokeRequest(MethodWatchComplete).
				WithActor(haltTestActorType, key).
				WithContentType(invokev1.ProtobufContentType).
				WithMetadata(md),
			func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
				got = served{
					data: res.GetMessage().GetData().GetValue(),
					id:   deliveryOf(res.GetHeaders()),
				}
				return true, nil
			})
		if targeterrors.IsClosed(err) {
			continue
		}
		require.NoError(t, err, "the watch stream on %s was served nothing", key)
		return got
	}
}

// ackingWatch is the metadata of the activity watch stream of a waiter that
// acknowledges deliveries.
func ackingWatch() map[string][]string {
	return map[string][]string{
		MetadataTaskType:  {TaskTypeActivity},
		MetadataWatchAcks: {"true"},
	}
}

// awaitTwins waits for the completion parked on from and its twin on to, and
// returns their delivery ID.
func (tt *twinTest) awaitTwins(t *testing.T, from, to string) string {
	t.Helper()
	var id string
	require.Eventually(t, func() bool {
		id = tt.parked(from)
		return id != "" && tt.parked(to) != ""
	}, 5*time.Second, 5*time.Millisecond, "no copy was forwarded to %s", to)
	require.Equal(t, id, tt.parked(to), "the two copies have different delivery IDs")
	return id
}

// awaitDropped waits until the copy with delivery ID id on key was
// acknowledged there, is gone, and its actor deactivated.
func (tt *twinTest) awaitDropped(t *testing.T, key, id string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Contains(c, tt.acksTo(key), id, "the copy on %s was not acknowledged", key)
		assert.Empty(c, tt.parked(key), "the copy on %s is still parked", key)
		assert.False(c, tt.active(key), "the actor of %s is still active", key)
	}, 5*time.Second, 5*time.Millisecond)
}

// Test_twinStaysUntilTaken covers a 1.18 waiter whose watch reaches the
// legacy key long after the result was reported to the new key. The copy
// forwarded there is still served, and the copy on the new key then goes.
func Test_twinStaysUntilTaken(t *testing.T) {
	t.Parallel()

	tt := newTwinTest(t, false)
	tt.complete(t, twinNewKey, []byte("result"))
	require.Eventually(t, func() bool { return tt.parked(twinLegacyKey) != "" }, 5*time.Second, time.Millisecond,
		"no copy was forwarded to the legacy key")
	id := tt.parked(twinNewKey)

	time.Sleep(300 * time.Millisecond)
	got := tt.watch(t, twinLegacyKey, nil)
	assert.Equal(t, []byte("result"), got.data)
	tt.awaitDropped(t, twinNewKey, id)
}

// Test_twinClaimDropsLegacyCopy covers a cluster of one version: the waiter
// claims the result on the new key, and the copy forwarded to the legacy key
// goes with its actor.
func Test_twinClaimDropsLegacyCopy(t *testing.T) {
	t.Parallel()

	tt := newTwinTest(t, false)
	tt.complete(t, twinNewKey, []byte("result"))
	id := tt.awaitTwins(t, twinNewKey, twinLegacyKey)

	assert.Equal(t, []byte("result"), tt.claim(t, twinNewKey))
	tt.awaitDropped(t, twinLegacyKey, id)
}

// Test_twinWatchWithoutAcksDropsNewCopy covers a result reported by a 1.18
// daprd to the legacy key, which an executor of this build owns. A 1.18
// waiter takes it there with a watch that sends no acknowledgement, and the
// copy forwarded to the new key goes.
func Test_twinWatchWithoutAcksDropsNewCopy(t *testing.T) {
	t.Parallel()

	tt := newTwinTest(t, false)
	tt.complete(t, twinLegacyKey, []byte("result"))
	id := tt.awaitTwins(t, twinLegacyKey, twinNewKey)

	assert.Equal(t, []byte("result"), tt.watch(t, twinLegacyKey, nil).data)
	tt.awaitDropped(t, twinNewKey, id)
}

// Test_twinWatcherAckDropsOtherCopy covers a waiter that takes the result on
// the new key with a watch that acknowledges it. Its acknowledgement settles
// the result there, and the copy forwarded to the legacy key goes.
func Test_twinWatcherAckDropsOtherCopy(t *testing.T) {
	t.Parallel()

	tt := newTwinTest(t, false)
	tt.complete(t, twinNewKey, []byte("result"))
	id := tt.awaitTwins(t, twinNewKey, twinLegacyKey)

	got := tt.watch(t, twinNewKey, ackingWatch())
	require.Equal(t, []byte("result"), got.data)
	require.Equal(t, id, got.id)
	assert.Empty(t, tt.acksTo(twinLegacyKey), "the copy on the legacy key went before the watcher acknowledged")

	_, err := tt.f.GetOrCreate(twinNewKey).InvokeMethod(t.Context(),
		internalsv1pb.NewInternalInvokeRequest(MethodAck).
			WithActor(haltTestActorType, twinNewKey).
			WithContentType(invokev1.ProtobufContentType).
			WithMetadata(map[string][]string{MetadataDelivery: {id}}))
	require.NoError(t, err)
	tt.awaitDropped(t, twinLegacyKey, id)
}

// Test_twinAckBeforeCopy covers a claim on the new key that acknowledges the
// twin before the forward reaches the legacy key. The copy is dropped when it
// arrives, its actor deactivates, and nothing is acknowledged back.
func Test_twinAckBeforeCopy(t *testing.T) {
	t.Parallel()

	tt := newTwinTest(t, true)
	tt.complete(t, twinNewKey, []byte("result"))
	id := tt.parked(twinNewKey)
	require.NotEmpty(t, id)

	assert.Equal(t, []byte("result"), tt.claim(t, twinNewKey))
	require.Eventually(t, func() bool { return slices.Contains(tt.acksTo(twinLegacyKey), id) }, 5*time.Second, time.Millisecond,
		"the claim did not acknowledge the twin on the legacy key")

	close(tt.hold)
	select {
	case <-tt.fwdDone:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the forward to the legacy key did not return")
	}
	require.Eventually(t, func() bool { return !tt.active(twinLegacyKey) }, 5*time.Second, time.Millisecond,
		"the actor that dropped the late copy is still active")
	assert.Never(t, func() bool { return len(tt.acksTo(twinNewKey)) > 0 }, 300*time.Millisecond, 10*time.Millisecond,
		"the dropped copy acknowledged the copy its own acknowledgement came from")
}

// Test_twinMarkSurvivesHandoff covers the actor of the new key retiring
// before the waiter claims the result. The result moves to the key's new
// owner as a twin, and the claim there still drops the copy on the legacy
// key.
func Test_twinMarkSurvivesHandoff(t *testing.T) {
	t.Parallel()

	tt := newTwinTest(t, false)
	tt.complete(t, twinNewKey, []byte("result"))
	id := tt.awaitTwins(t, twinNewKey, twinLegacyKey)

	require.NoError(t, tt.f.GetOrCreate(twinNewKey).Deactivate(t.Context()))
	require.Eventually(t, func() bool { return tt.parked(twinNewKey) == id }, 5*time.Second, time.Millisecond,
		"the result was not handed off")

	assert.Equal(t, []byte("result"), tt.claim(t, twinNewKey))
	tt.awaitDropped(t, twinLegacyKey, id)
}

// Test_twinClaimDuringSend covers a claim that takes a twin while a watch
// stream that acknowledges deliveries is still sending it: send holds a
// completion before it streams it, so a claim can take it from there. The
// claim must not change the completion the stream is reading. Run it with
// -race.
func Test_twinClaimDuringSend(t *testing.T) {
	t.Parallel()

	tt := newTwinTest(t, false)
	tt.complete(t, twinNewKey, []byte("result"))
	tt.awaitTwins(t, twinNewKey, twinLegacyKey)

	sending := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = tt.f.GetOrCreate(twinNewKey).InvokeStream(t.Context(),
			internalsv1pb.NewInternalInvokeRequest(MethodWatchComplete).
				WithActor(haltTestActorType, twinNewKey).
				WithContentType(invokev1.ProtobufContentType).
				WithMetadata(ackingWatch()),
			func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
				close(sending)
				// As the stream serialises the response while the claim runs.
				for end := time.Now().Add(200 * time.Millisecond); time.Now().Before(end); {
					_, _ = proto.Marshal(res)
				}
				return true, nil
			})
	}()
	select {
	case <-sending:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the watch stream was served nothing")
	}

	assert.Equal(t, []byte("result"), tt.claim(t, twinNewKey))
	<-done
}
