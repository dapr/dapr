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

package disseminator

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/internal/placement/loops"
	tablefake "github.com/dapr/dapr/pkg/actors/table/fake"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	loopfake "github.com/dapr/kit/events/loop/fake"
)

func v2Tables(entries map[string][]string) *schedulerv1pb.PlacementTables {
	t := &schedulerv1pb.PlacementTables{
		HashAlgorithm: schedulerv1pb.HashAlgorithm_HASH_ALGORITHM_RENDEZVOUS,
		Entries:       make(map[string]*schedulerv1pb.PlacementTable),
	}
	for actorType, addrs := range entries {
		hosts := make(map[string]*schedulerv1pb.PlacementHost, len(addrs))
		for _, addr := range addrs {
			hosts[addr] = &schedulerv1pb.PlacementHost{Address: addr, AppId: "app"}
		}
		t.Entries[actorType] = &schedulerv1pb.PlacementTable{Hosts: hosts}
	}
	return t
}

func newTestDisseminatorV2(t *testing.T) *disseminator {
	t.Helper()

	diss, _, _ := newTestDisseminator(t)
	diss.schedulerPlacement = true
	diss.v2Rounds = make(map[uint64]*v2Round)
	diss.v2Completed = make(map[uint64]struct{})

	return diss
}

func collectAcks(diss *disseminator) *[]*loops.Ack {
	acks := new([]*loops.Ack)
	diss.streamLoop = loopfake.New[loops.EventStream]().
		WithEnqueue(func(e loops.EventStream) {
			if send, ok := e.(*loops.StreamSend); ok && send.Ack != nil {
				*acks = append(*acks, send.Ack)
			}
		})
	return acks
}

func TestHandleOrderV2_SnapshotAndReadiness(t *testing.T) {
	diss := newTestDisseminatorV2(t)
	acks := collectAcks(diss)

	// Startup snapshot: empty scope, all types, followed by readiness.
	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{Op: loops.OrderLock, Version: 1, Partial: true},
	}))
	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{
			Op:       loops.OrderUpdate,
			Version:  1,
			Partial:  true,
			Versions: map[string]uint64{"t1": 1},
			V2Tables: v2Tables(map[string][]string{"t1": {"a:1"}}),
		},
	}))
	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{Op: loops.OrderUnlock, Version: 1, Partial: true},
	}))

	require.Len(t, *acks, 3)
	assert.Equal(t, loops.OrderLock, (*acks)[0].Op)
	assert.Equal(t, uint64(1), (*acks)[0].Version)
	assert.Equal(t, loops.OrderUpdate, (*acks)[1].Op)
	assert.Equal(t, loops.OrderUnlock, (*acks)[2].Op)

	// The fake actor table hosts no types, so the sidecar is ready after the
	// first completed round.
	assert.True(t, diss.ready.Load())
	assert.Empty(t, diss.v2Rounds)
}

func TestHandleOrderV2_ConcurrentDisjointRounds(t *testing.T) {
	diss := newTestDisseminatorV2(t)
	collectAcks(diss)

	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{Op: loops.OrderLock, Version: 7, Scope: []string{"t1"}, Partial: true},
	}))
	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{Op: loops.OrderLock, Version: 8, Scope: []string{"t2"}, Partial: true},
	}))

	assert.Len(t, diss.v2Rounds, 2)
	assert.True(t, diss.inflight.IsBlocked("t1"))
	assert.True(t, diss.inflight.IsBlocked("t2"))

	// Completing round 8 releases t2 only.
	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{
			Op:       loops.OrderUpdate,
			Version:  8,
			Partial:  true,
			Versions: map[string]uint64{"t2": 1},
			V2Tables: v2Tables(map[string][]string{"t2": {"b:1"}}),
		},
	}))
	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{Op: loops.OrderUnlock, Version: 8, Scope: []string{"t2"}, Partial: true},
	}))

	assert.False(t, diss.inflight.IsBlocked("t2"))
	assert.True(t, diss.inflight.IsBlocked("t1"))
	assert.Len(t, diss.v2Rounds, 1)
}

func TestHandleOrderV2_UnknownSeq(t *testing.T) {
	t.Run("a seq that never completed here closes the stream", func(t *testing.T) {
		diss := newTestDisseminatorV2(t)

		var streamClosed bool
		diss.streamLoop = loopfake.New[loops.EventStream]().
			WithClose(func(loops.EventStream) { streamClosed = true })

		require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
			Order: &loops.Order{Op: loops.OrderUpdate, Version: 99, Partial: true},
		}))
		assert.True(t, streamClosed)
	})

	t.Run("a completed round's re-sent phases are acked and ignored", func(t *testing.T) {
		diss := newTestDisseminatorV2(t)
		acks := collectAcks(diss)

		require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
			Order: &loops.Order{Op: loops.OrderLock, Version: 3, Partial: true},
		}))
		require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
			Order: &loops.Order{Op: loops.OrderUnlock, Version: 3, Partial: true},
		}))

		require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
			Order: &loops.Order{Op: loops.OrderUpdate, Version: 3, Partial: true},
		}))
		require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
			Order: &loops.Order{Op: loops.OrderUnlock, Version: 3, Partial: true},
		}))

		require.Len(t, *acks, 4)
		assert.Equal(t, loops.OrderUpdate, (*acks)[2].Op)
		assert.Equal(t, loops.OrderUnlock, (*acks)[3].Op)
		assert.Empty(t, diss.v2Rounds)
	})
}

func TestHandleOrderV2_MergeErrorClosesStream(t *testing.T) {
	diss := newTestDisseminatorV2(t)

	var streamClosed bool
	diss.streamLoop = loopfake.New[loops.EventStream]().
		WithClose(func(loops.EventStream) { streamClosed = true })

	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{Op: loops.OrderLock, Version: 1, Partial: true},
	}))

	bad := v2Tables(map[string][]string{"t1": {"a:1"}})
	bad.HashAlgorithm = schedulerv1pb.HashAlgorithm_HASH_ALGORITHM_UNKNOWN
	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{Op: loops.OrderUpdate, Version: 1, Partial: true, V2Tables: bad},
	}))
	assert.True(t, streamClosed)
}

func TestHandleTimeoutV2(t *testing.T) {
	diss := newTestDisseminatorV2(t)
	collectAcks(diss)

	require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{
		Order: &loops.Order{Op: loops.OrderLock, Version: 3, Scope: []string{"t1"}, Partial: true},
	}))

	var streamClosed bool
	diss.streamLoop = loopfake.New[loops.EventStream]().
		WithClose(func(loops.EventStream) { streamClosed = true })

	// A timeout for a completed/unknown round is ignored.
	diss.handleTimeout(t.Context(), &loops.DisseminationTimeout{Version: 99})
	assert.False(t, streamClosed)

	// A timeout for an in-flight round closes the stream.
	diss.handleTimeout(t.Context(), &loops.DisseminationTimeout{Version: 3})
	assert.True(t, streamClosed)
}

// The scheduler answers the first report of a stream with a snapshot which
// leaves out the actor types the report changes, and places them in the round
// which follows. Lookups of those types wait for that round, and the sidecar
// is not ready before it.
func TestHandleOrderV2_ReportedTypesWaitForTheirRound(t *testing.T) {
	newDiss := func(t *testing.T) *disseminator {
		t.Helper()
		diss := newTestDisseminatorV2(t)
		collectAcks(diss)
		diss.actorTable = tablefake.New().WithTypes(func() []string { return []string{"abc"} })
		t.Cleanup(func() {
			diss.inflight.Close(nil)
			diss.wg.Wait()
		})
		diss.handleReportHost(&loops.ReportHost{Report: &loops.Report{
			Address:    "localhost:3500",
			ActorTypes: []string{"abc"},
		}})
		return diss
	}

	lookup := func(t *testing.T, diss *disseminator, actorType string) chan *loops.LookupResponse {
		t.Helper()
		resp := make(chan *loops.LookupResponse, 1)
		diss.handleLookupRequest(&loops.LookupRequest{
			Request:  &api.LookupActorRequest{ActorType: actorType, ActorID: "0"},
			Context:  t.Context(),
			Response: resp,
		})
		return resp
	}

	answered := func(t *testing.T, resp chan *loops.LookupResponse) *loops.LookupResponse {
		t.Helper()
		select {
		case r := <-resp:
			require.NoError(t, r.Error)
			r.Cancel(nil)
			return r
		default:
			require.Fail(t, "the lookup was not answered")
			return nil
		}
	}

	orders := func(t *testing.T, diss *disseminator, orders ...*loops.Order) {
		t.Helper()
		for _, order := range orders {
			require.NoError(t, diss.handleOrderV2(t.Context(), &loops.StreamOrder{Order: order}))
		}
	}

	snapshot := []*loops.Order{
		{Op: loops.OrderLock, Version: 1, Partial: true},
		{
			Op: loops.OrderUpdate, Version: 1, Partial: true,
			Versions: map[string]uint64{"other": 1},
			V2Tables: v2Tables(map[string][]string{"other": {"b:1"}}),
		},
		{Op: loops.OrderUnlock, Version: 1, Partial: true},
	}
	round := []*loops.Order{
		{Op: loops.OrderLock, Version: 2, Scope: []string{"abc"}, Partial: true},
		{
			Op: loops.OrderUpdate, Version: 2, Scope: []string{"abc"}, Partial: true,
			Versions: map[string]uint64{"abc": 1},
			V2Tables: v2Tables(map[string][]string{"abc": {"localhost:3500"}}),
		},
		{Op: loops.OrderUnlock, Version: 2, Scope: []string{"abc"}, Partial: true},
	}

	t.Run("a reported type waits for its round", func(t *testing.T) {
		diss := newDiss(t)
		abc := lookup(t, diss, "abc")

		orders(t, diss, snapshot...)
		assert.False(t, diss.ready.Load())
		assert.Empty(t, abc, "a lookup of a reported type was answered before its round")
		answered(t, lookup(t, diss, "other"))

		orders(t, diss, round...)
		assert.True(t, diss.ready.Load())
		assert.True(t, answered(t, abc).Response.Local)
	})

	t.Run("its remote hosts are not settled before its round", func(t *testing.T) {
		diss := newDiss(t)
		var completed []*loops.RoundCompleted
		diss.placementLoop = loopfake.New[loops.EventPlace]().WithEnqueue(func(e loops.EventPlace) {
			if rc, ok := e.(*loops.RoundCompleted); ok {
				completed = append(completed, rc)
			}
		})

		orders(t, diss, snapshot...)
		require.Len(t, completed, 1)
		assert.Contains(t, completed[0].Pending, "abc")

		orders(t, diss, round...)
		require.Len(t, completed, 2)
		assert.NotContains(t, completed[1].Pending, "abc")
	})

	t.Run("a later report on the stream does not wait", func(t *testing.T) {
		diss := newDiss(t)
		orders(t, diss, snapshot...)
		orders(t, diss, round...)

		diss.handleReportHost(&loops.ReportHost{Report: &loops.Report{
			Address:    "localhost:3500",
			ActorTypes: []string{"abc"},
		}})
		assert.Empty(t, diss.awaitingRound)
		assert.True(t, answered(t, lookup(t, diss, "abc")).Response.Local)
	})

	t.Run("a halt meanwhile does not end the wait", func(t *testing.T) {
		diss := newDiss(t)
		events := make(chan loops.EventDiss, 10)
		diss.loop = loopfake.New[loops.EventDiss]().WithEnqueue(func(e loops.EventDiss) { events <- e })

		done := make(chan error, 1)
		diss.handleHaltActorTypes(&loops.HaltActorTypes{
			ActorTypes: []string{"abc"},
			Halt:       func(context.Context) error { return nil },
			Done:       done,
		})
		diss.handleHaltActorTypesDrained(t.Context(), recvDrained(t, events))
		require.NoError(t, <-done)

		abc := lookup(t, diss, "abc")
		orders(t, diss, snapshot...)
		assert.False(t, diss.ready.Load())
		assert.Empty(t, abc, "a lookup of a reported type was answered before its round")

		orders(t, diss, round...)
		assert.True(t, diss.ready.Load())
		assert.True(t, answered(t, abc).Response.Local)
	})
}
