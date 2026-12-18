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

package pull

import (
	"testing"

	"github.com/diagridio/go-etcd-cron/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
)

func TestDispatcher_AddStreamEligibility(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 0, 0)
	addr := "10.0.0.1:50001"

	h.d.AddStream(7, &schedulerv1pb.WatchJobsRequestInitial{
		AppId:          testAppID,
		ActorTypes:     []string{testActorType, "other"},
		ActorAddress:   &addr,
		PullActorTypes: []string{testActorType, "nothosted"},
	})

	require.Len(t, h.d.pools[testActorType], 1)
	p := h.d.pools[testActorType][0]
	assert.Equal(t, "myapp/"+addr, p.sidecar)
	require.Len(t, p.streams, 1)
	assert.Equal(t, uint64(7), p.streams[0].idx)
	assert.Zero(t, p.streams[0].credit, "nothing is granted until the sidecar grants it")
	assert.NotContains(t, h.d.pools, "nothosted", "a type the stream does not host is ignored")
	assert.Equal(t, "myapp/"+addr, h.d.streams[7])

	h.d.AddStream(9, &schedulerv1pb.WatchJobsRequestInitial{AppId: "otherapp", ActorAddress: &addr})
	assert.NotEqual(t, h.d.streams[7], h.d.streams[9], "another app reporting the same address is another sidecar")

	h.d.AddStream(8, &schedulerv1pb.WatchJobsRequestInitial{ActorTypes: []string{testActorType}})
	assert.Equal(t, "idx:8", h.d.streams[8], "a stream without an actor address is its own sidecar")
	assert.Len(t, h.d.pools[testActorType], 1, "no pull actor types, no pool")
}

func TestDispatcher_GrantsGoOnTheirOwnStream(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, 1)

	// The same sidecar reconnects (actor types changed) and, for a while,
	// holds two streams in one pool. A delivery goes on the stream whose
	// grant it uses.
	h.dispatched = append(h.dispatched, nil)
	second := h.addStreamFor(t, 1, addr(0), &schedulerv1pb.WatchJobsRequestInitial{
		PullActorTypes: []string{testActorType},
	})
	require.Len(t, h.d.pools[testActorType], 1, "one pool per sidecar, not per stream")
	require.Len(t, h.pool(0).streams, 2)
	assert.Equal(t, 2, h.d.sidecars[sidecarOf(0)].streams)

	first := h.trigger("wf::1::0", "act")
	parked := h.trigger("wf::2::0", "act")
	h.handle(first)
	h.handle(parked)

	assert.Len(t, h.dispatched[0], 1)
	assert.True(t, first.Granted)
	assert.Empty(t, h.dispatched[1], "the newer stream holds no grant")
	assert.Equal(t, 1, h.d.pending[testActorType].len(), "the second trigger waits for a grant")

	// The old stream closing does not remove the sidecar.
	h.closeStream(t, 0)
	require.Len(t, h.d.pools[testActorType], 1)
	require.Len(t, h.pool(0).streams, 1)
	assert.Equal(t, second, h.pool(0).streams[0].idx)
	assert.Equal(t, 1, h.d.pending[testActorType].len())

	h.ack(t, first)
	h.grantOn(second, 1)
	require.Len(t, h.dispatched[1], 1)
	assert.Same(t, parked, h.dispatched[1][0])
}

func TestDispatcher_NewStreamDrainsPending(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, 1)

	h.handle(h.trigger("wf::1::0", "act"))
	parked := h.trigger("wf::2::0", "act")
	h.handle(parked)
	require.Equal(t, 1, h.d.pending[testActorType].len())

	h.dispatched = append(h.dispatched, nil)
	h.addStream(t, 1, 1)

	require.Len(t, h.dispatched[1], 1, "a newly connected sidecar with slots takes the parked trigger")
	assert.Same(t, parked, h.dispatched[1][0])
}

func TestDispatcher_LastStreamClosingReturnsPending(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, 1)

	running := h.trigger("wf::1::0", "act")
	parked := h.trigger("wf::2::0", "act")
	h.handle(running)
	h.handle(parked)
	require.Equal(t, 1, h.d.pending[testActorType].len())

	h.closeStream(t, 0, running)

	assert.Equal(t, api.TriggerResponseResult_UNDELIVERABLE, h.resultOf(t, parked), "parked triggers go back to the cron for retry")
	assert.NotContains(t, h.results, running, "the running trigger waits for its sidecar to reattach")
	assert.Empty(t, h.d.pending)
	assert.Empty(t, h.d.pools)
	f := h.d.sidecars[sidecarOf(0)].flights[key("wf::1::0")]
	require.NotNil(t, f)
	assert.True(t, f.orphaned)
	assert.NotNil(t, f.timer)
}

func TestDispatcher_GrantsAddUpPerStream(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, 2)
	h.handle(h.trigger("wf::1::0", "act"))
	require.Equal(t, uint32(1), h.credit(0))

	h.d.HandleGrant(&loops.PullGrant{StreamIDx: 99, ActorType: testActorType, Count: 9})
	h.d.HandleGrant(&loops.PullGrant{StreamIDx: 0, ActorType: "other", Count: 9})
	assert.Equal(t, uint32(1), h.credit(0))
	h.grant(0, 3)
	assert.Equal(t, uint32(4), h.credit(0))
}

func TestDispatcher_ResultForUnknownReminderIsDropped(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, 1)

	running := h.trigger("wf::1::0", "act")
	h.handle(running)
	h.result(0, ref("wf::9::0"), schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
	h.d.HandleResult(&loops.PullResult{Namespace: "default", AppID: "otherapp", ActorAddress: addr(0), Reminder: ref("wf::1::0"), Status: schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS})
	h.pump(t)
	assert.Empty(t, h.results)
}

func TestDispatcher_ResultAfterItsStreamClosed(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, 1)

	running := h.trigger("wf::1::0", "act")
	h.handle(running)
	require.Len(t, h.dispatched[0], 1)

	// The stream closes while its receive loop still holds a result by
	// reference, which reaches the connections loop afterwards.
	h.closeStream(t, 0, running)
	h.result(0, ref("wf::1::0"), schedulerv1pb.WatchJobsRequestResultStatus_SUCCESS)
	h.pump(t)
	assert.Equal(t, api.TriggerResponseResult_SUCCESS, h.resultOf(t, running), "the sidecar still holds the flight")
}

func TestDispatcher_GrantFromClosedStreamIsIgnored(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, 1)

	// The sidecar reconnects. Its old stream's last grant arrives after the
	// old stream has closed, and the sidecar freed it.
	h.dispatched = append(h.dispatched, nil)
	second := h.addStreamFor(t, 1, addr(0), &schedulerv1pb.WatchJobsRequestInitial{
		PullActorTypes: []string{testActorType},
	})
	h.closeStream(t, 0)
	assert.Zero(t, h.credit(0), "the closed stream's grants are gone with it")
	h.grantOn(0, 5)
	assert.Zero(t, h.credit(0), "a grant from a closed stream is ignored")

	h.grantOn(second, 2)
	assert.Equal(t, uint32(2), h.credit(0))
}
