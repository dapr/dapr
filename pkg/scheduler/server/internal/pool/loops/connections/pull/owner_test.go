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

	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/serialize"
)

const testWorkflowType = "dapr.internal.default.myapp.workflow"

// newOwnerHarness connects one sidecar per entry of slots, each offering that
// many slots, with owners mapping a workflow instance to the index of the
// sidecar that owns it.
func newOwnerHarness(t testing.TB, owners map[string]int, slots ...uint32) *harness {
	t.Helper()
	h := newHarness(t, 0, 0)
	h.dispatched = make([][]*loops.TriggerRequest, len(slots))
	h.d.opts.Owner = func(actorType, actorID string) (string, bool) {
		i, ok := owners[actorID]
		return addr(i), ok
	}
	for i, n := range slots {
		h.addStreamFor(t, i, addr(i), &schedulerv1pb.WatchJobsRequestInitial{
			ActorTypes: []string{testWorkflowType, testActorType},
			PullSlots: []*schedulerv1pb.PullSlots{
				{ActorType: testWorkflowType, Free: n},
				{ActorType: testActorType, Free: n},
			},
		})
	}
	return h
}

func (h *harness) turn(instanceID string, level schedulerv1pb.PriorityLevel) *loops.TriggerRequest {
	req := &loops.TriggerRequest{Job: &internalsv1pb.JobEvent{
		Key:  serialize.ActorReminderKey("default", testWorkflowType, instanceID, "new-event-1"),
		Name: "new-event-1",
		Metadata: &schedulerv1pb.JobMetadata{
			Namespace: "default",
			AppId:     testAppID,
			Pull:      new(true),
			Priority:  &schedulerv1pb.JobPriority{Level: level.Enum()},
			Target: &schedulerv1pb.JobTargetMetadata{Type: &schedulerv1pb.JobTargetMetadata_Actor{
				Actor: &schedulerv1pb.TargetActorReminder{Type: testWorkflowType, Id: instanceID},
			}},
		},
	}}
	req.ResultFn = func(r api.TriggerResponseResult) { h.results[req] = r }
	return req
}

func (h *harness) reportTurns(i int, free uint32) {
	p := h.d.poolOf(testWorkflowType, sidecarOf(i))
	h.d.HandleSlots(&loops.PullSlotsUpdate{StreamIDx: p.streams[len(p.streams)-1], AppID: testAppID, ActorAddress: addr(i), ActorType: testWorkflowType, Free: free})
}

func TestDispatcher_TurnGoesToItsOwner(t *testing.T) {
	t.Parallel()
	h := newOwnerHarness(t, map[string]int{"wf-a": 0}, 1, 5)

	turn := h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(turn)
	require.Len(t, h.dispatched[0], 1, "the owner takes it though the other sidecar has more slots")
	assert.Same(t, turn, h.dispatched[0][0])
	assert.Empty(t, h.dispatched[1])
}

func TestDispatcher_TurnWaitsForItsOwner(t *testing.T) {
	t.Parallel()
	h := newOwnerHarness(t, map[string]int{"wf-a": 0, "wf-b": 0, "wf-c": 1}, 1, 1)

	a := h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	b := h.turn("wf-b", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	c := h.turn("wf-c", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(a)
	h.handle(b)
	assert.Len(t, h.dispatched[0], 1)
	assert.Empty(t, h.dispatched[1], "the other sidecar's free slot does not take a turn it does not own")
	assert.Equal(t, 1, h.d.pending[testWorkflowType].len())

	h.handle(c)
	require.Len(t, h.dispatched[1], 1, "a turn the other sidecar owns takes its slot")
	assert.Same(t, c, h.dispatched[1][0])

	h.reportTurns(0, 1)
	require.Len(t, h.dispatched[0], 2, "the owner's freed slot takes the waiting turn")
	assert.Same(t, b, h.dispatched[0][1])
	assert.NotContains(t, h.d.pending, testWorkflowType)
}

func TestDispatcher_TurnBehindAFullOwnerDoesNotBlockOthers(t *testing.T) {
	t.Parallel()
	h := newOwnerHarness(t, map[string]int{"busy-0": 0, "busy-1": 1, "critical": 0, "low": 1}, 1, 1)
	h.handle(h.turn("busy-0", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.handle(h.turn("busy-1", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))

	critical := h.turn("critical", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_CRITICAL)
	low := h.turn("low", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_LOW)
	h.handle(critical)
	h.handle(low)
	require.Equal(t, 2, h.d.pending[testWorkflowType].len())

	h.reportTurns(1, 1)
	require.Len(t, h.dispatched[1], 2)
	assert.Same(t, low, h.dispatched[1][1])
	assert.Equal(t, 1, h.d.pending[testWorkflowType].len())

	h.reportTurns(0, 1)
	require.Len(t, h.dispatched[0], 2)
	assert.Same(t, critical, h.dispatched[0][1])
}

func TestDispatcher_TurnsOfOneOwnerGoInPriorityOrder(t *testing.T) {
	t.Parallel()
	h := newOwnerHarness(t, map[string]int{"busy": 0, "low": 0, "critical": 0}, 1, 1)
	h.handle(h.turn("busy", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))

	low := h.turn("low", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_LOW)
	critical := h.turn("critical", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_CRITICAL)
	h.handle(low)
	h.handle(critical)
	assert.Empty(t, h.dispatched[1], "neither goes to the sidecar that does not own it")

	h.reportTurns(0, 1)
	require.Len(t, h.dispatched[0], 2)
	assert.Same(t, critical, h.dispatched[0][1], "the critical turn goes first though it arrived second")
}

func TestDispatcher_TurnOwnerWithoutSlotsUsesRegularRouting(t *testing.T) {
	t.Parallel()
	h := newOwnerHarness(t, map[string]int{"wf-a": 7}, 1, 1)

	turn := h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(turn)
	assert.Equal(t, []*loops.TriggerRequest{turn}, h.routed, "regular routing reaches the owner")
	assert.Equal(t, 0, h.totalDispatched())
}

func TestDispatcher_TurnWithoutAKnownOwnerGoesAnywhere(t *testing.T) {
	t.Parallel()
	h := newOwnerHarness(t, map[string]int{}, 1, 5)

	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	assert.Len(t, h.dispatched[1], 1, "the sidecar with the most slots, as before")
}

func TestDispatcher_ActivityIgnoresOwner(t *testing.T) {
	t.Parallel()
	h := newOwnerHarness(t, map[string]int{"wf::1::0": 0}, 1, 5)

	h.handle(h.trigger("wf::1::0", "act"))
	assert.Len(t, h.dispatched[1], 1, "an activity runs anywhere")
}

func TestDispatcher_ParkedTurnRequeuedWhenItsOwnerLeaves(t *testing.T) {
	t.Parallel()
	h := newOwnerHarness(t, map[string]int{"busy": 0, "waiting": 0}, 1, 1)
	busy := h.turn("busy", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(busy)
	waiting := h.turn("waiting", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(waiting)
	require.Equal(t, 1, h.d.pending[testWorkflowType].len())

	h.closeStream(t, h.d.poolOf(testWorkflowType, sidecarOf(0)).streams[0], busy)
	assert.Contains(t, h.routed, waiting, "the owner left, so regular routing takes it")
	assert.NotContains(t, h.d.pending, testWorkflowType)
}

func TestDispatcher_RefusedTurnWhoseOwnerHasNoSlotsUsesRegularRouting(t *testing.T) {
	t.Parallel()
	owners := map[string]int{"wf-a": 0}
	h := newOwnerHarness(t, owners, 1, 1)

	turn := h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(turn)
	require.Len(t, h.dispatched[0], 1)

	owners["wf-a"] = 7
	turn.Repark()
	h.pump(t)
	require.Len(t, h.routed, 1, "regular routing reaches the new owner")
	assert.NotContains(t, h.d.pending, testWorkflowType)
}

func TestDispatcher_DrainReleasedSkipsTurnsWaitingForTheirOwner(t *testing.T) {
	t.Parallel()
	owners := map[string]int{"busy": 0, "a": 0, "b": 0}
	h := newOwnerHarness(t, owners, 1, 1)
	var lookups int
	owner := h.d.opts.Owner
	h.d.opts.Owner = func(actorType, actorID string) (string, bool) {
		lookups++
		return owner(actorType, actorID)
	}
	h.handle(h.turn("busy", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.handle(h.turn("a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.handle(h.turn("b", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	require.Equal(t, 2, h.d.pending[testWorkflowType].len())

	h.d.Drain()
	scanned := lookups
	h.d.DrainReleased()
	h.d.DrainReleased()
	assert.Equal(t, scanned, lookups, "a gate release does not look them up again")

	h.d.Drain()
	assert.Greater(t, lookups, scanned, "a drain after a join or leave does, since the workflows may have moved")

	h.reportTurns(0, 1)
	assert.Len(t, h.dispatched[0], 2)
}

func TestDispatcher_ReportDrainsOnlyTheSidecarsOwnTurnsAndUnowned(t *testing.T) {
	t.Parallel()
	owners := map[string]int{"busy": 0, "a": 0, "free": 1}
	h := newOwnerHarness(t, owners, 1, 0)
	h.handle(h.turn("busy", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.handle(h.turn("a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_CRITICAL))
	h.handle(h.turn("free", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_LOW))
	// No owner known and no slot anywhere.
	h.handle(h.turn("any", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	require.Equal(t, 3, h.d.pending[testWorkflowType].len())

	looked := make(map[string]int)
	owner := h.d.opts.Owner
	h.d.opts.Owner = func(actorType, actorID string) (string, bool) {
		looked[actorID]++
		return owner(actorType, actorID)
	}
	h.reportTurns(1, 2)
	require.Len(t, h.dispatched[1], 2, "the turn parked for sidecar 1 and the one with no owner")
	assert.Equal(t, "any", h.dispatched[1][0].Job.GetMetadata().GetTarget().GetActor().GetId(), "normal before low")
	assert.Equal(t, "free", h.dispatched[1][1].Job.GetMetadata().GetTarget().GetActor().GetId())
	assert.Zero(t, looked["a"], "the turn parked for the full sidecar is not touched")
	assert.Equal(t, 1, h.d.pending[testWorkflowType].len())

	h.reportTurns(0, 1)
	require.Len(t, h.dispatched[0], 2)
	assert.Equal(t, "a", h.dispatched[0][1].Job.GetMetadata().GetTarget().GetActor().GetId())
}

func TestDispatcher_DrainLooksUpEachOwnerOnce(t *testing.T) {
	t.Parallel()
	owners := map[string]int{"busy": 0, "a": 0, "b": 0, "c": 0}
	h := newOwnerHarness(t, owners, 1, 0)
	h.gates[testWorkflowType+":gated"] = &gate{limit: 1, current: 1}
	h.handle(h.turn("busy", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	a := h.turn("a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	a.Job.Metadata.ConcurrencyKey = new("gated")
	h.handle(a)
	h.handle(h.turn("b", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.handle(h.turn("c", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	require.Equal(t, 3, h.d.pending[testWorkflowType].len())

	looked := make(map[string]int)
	owner := h.d.opts.Owner
	h.d.opts.Owner = func(actorType, actorID string) (string, bool) {
		looked[actorID]++
		return owner(actorType, actorID)
	}
	// The gated turn is offered before each of the two that go.
	h.reportTurns(0, 2)
	require.Len(t, h.dispatched[0], 3)
	assert.Equal(t, 1, looked["a"], "a turn offered twice in one drain is looked up once")
	assert.Equal(t, 1, h.d.pending[testWorkflowType].len())
}

func TestDispatcher_TurnMovesLanesWhenItsOwnerChanges(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5, 0)

	// wf-held holds sidecar 0's one slot and wf-a waits for it, both learned.
	h.handle(h.turn("wf-held", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	require.Len(t, h.dispatched[0], 1)
	require.Equal(t, 1, h.d.pending[testWorkflowType].len())
	h.reportTurns(1, 0)
	h.reportTurns(1, 1)
	assert.Len(t, h.dispatched[1], 2, "a report from a sidecar that does not own it does not offer it")

	// Sidecar 1 reconnects listing another turn of wf-a as running and hands
	// it back: placement moved wf-a to sidecar 2.
	timer := &schedulerv1pb.ActorReminderRef{ActorType: testWorkflowType, ActorId: "wf-a", Name: "timer-1"}
	h.addStreamFor(t, 1, addr(1), &schedulerv1pb.WatchJobsRequestInitial{
		ActorTypes:        []string{testWorkflowType, testActorType},
		InflightReminders: []*schedulerv1pb.ActorReminderRef{timer},
		PullSlots:         []*schedulerv1pb.PullSlots{{ActorType: testWorkflowType, Free: 5}},
	})
	h.d.HandleResult(&loops.PullResult{
		Namespace: "default", AppID: testAppID, ActorAddress: addr(1),
		Reminder:   timer,
		Status:     schedulerv1pb.WatchJobsRequestResultStatus_REDIRECTED,
		ActorOwner: addr(2),
	})
	assert.Empty(t, h.dispatched[2], "the new owner has no free slot yet")
	assert.Equal(t, 1, h.d.pending[testWorkflowType].len())

	h.reportTurns(2, 1)
	require.Len(t, h.dispatched[2], 1, "the new owner's freed slot takes the parked turn")
	assert.Equal(t, "wf-a", h.dispatched[2][0].Job.GetMetadata().GetTarget().GetActor().GetId())
	assert.Len(t, h.dispatched[0], 1)
}

func TestDispatcher_ForgottenOwnerMakesTheTurnEligibleForAnySidecar(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	h.handle(h.turn("wf-held", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	require.Equal(t, 1, h.d.pending[testWorkflowType].len(), "parked for its learned owner")
	h.reportTurns(1, 0)
	h.reportTurns(1, 1)
	assert.Len(t, h.dispatched[1], 2, "a free slot elsewhere does not take it")

	// Sidecar 1 reconnects listing another turn of wf-a as running, so the
	// cron's fire of it goes there, and sidecar 1 hands it back naming no
	// owner: the learned owner is forgotten.
	timer := &schedulerv1pb.ActorReminderRef{ActorType: testWorkflowType, ActorId: "wf-a", Name: "timer-1"}
	h.addStreamFor(t, 1, addr(1), &schedulerv1pb.WatchJobsRequestInitial{
		ActorTypes:        []string{testWorkflowType, testActorType},
		InflightReminders: []*schedulerv1pb.ActorReminderRef{timer},
		PullSlots:         []*schedulerv1pb.PullSlots{{ActorType: testWorkflowType, Free: 5}},
	})
	fired := h.turnNamed("wf-a", "timer-1")
	h.handle(fired)
	require.Len(t, h.dispatched[1], 3)
	h.redirect(t, 1, "")
	assert.Equal(t, api.TriggerResponseResult_FAILED, h.resultOf(t, fired))
	require.Len(t, h.dispatched[1], 4, "with no owner known, the first free sidecar takes it at once")
	assert.Equal(t, "wf-a", h.dispatched[1][3].Job.GetMetadata().GetTarget().GetActor().GetId())
	assert.Equal(t, "new-event-1", h.dispatched[1][3].Job.GetName())
	assert.NotContains(t, h.d.pending, testWorkflowType)
}

func TestDispatcher_EveryTurnOfAWorkflowWhoseOwnerLeftIsRequeued(t *testing.T) {
	t.Parallel()
	owners := map[string]int{"busy": 0, "wf": 0}
	h := newOwnerHarness(t, owners, 1, 1)
	busy := h.turn("busy", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(busy)
	first := h.turn("wf", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	second := h.turn("wf", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	second.Job.Key = serialize.ActorReminderKey("default", testWorkflowType, "wf", "timer-1")
	second.Job.Name = "timer-1"
	h.handle(first)
	h.handle(second)
	require.Equal(t, 2, h.d.pending[testWorkflowType].len())

	h.closeStream(t, h.d.poolOf(testWorkflowType, sidecarOf(0)).streams[0], busy)
	assert.Contains(t, h.routed, first)
	assert.Contains(t, h.routed, second, "the turn behind the first is handed back too")
	assert.NotContains(t, h.d.pending, testWorkflowType)
}

func TestDispatcher_GateBlockedRescansOnRelease(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1, 5)
	h.gates[testActorType+":act"] = &gate{limit: 1}

	first := h.trigger("wf::1::0", "act")
	second := h.trigger("wf::2::0", "act")
	h.handle(first)
	h.handle(second)
	require.Equal(t, 1, h.d.pending[testActorType].len())
	h.d.Drain()

	h.ack(t, first)
	assert.Len(t, h.dispatched[0], 2, "a released gate lets the parked trigger go")
}

func TestDispatcher_GateReleasesTakeTurnsAcrossOwners(t *testing.T) {
	t.Parallel()
	owners := map[string]int{"a-0": 0, "a-1": 0, "a-2": 0, "b-0": 1, "b-1": 1}
	// Slots to spare: the gate is the only limit.
	h := newOwnerHarness(t, owners, 5, 5)
	h.gates[testWorkflowType+":gated"] = &gate{limit: 1}
	gated := func(id string) *loops.TriggerRequest {
		turn := h.turn(id, schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
		turn.Job.Metadata.ConcurrencyKey = new("gated")
		return turn
	}
	running := gated("a-0")
	h.handle(running)
	require.Len(t, h.dispatched[0], 1)
	for _, id := range []string{"a-1", "a-2", "b-0", "b-1"} {
		h.handle(gated(id))
	}
	require.Equal(t, 4, h.d.pending[testWorkflowType].len(), "the gate holds them all, though both owners have slots")

	// Each release admits one turn, and the owners take turns.
	seen := map[*loops.TriggerRequest]bool{running: true}
	order := make([]string, 0, 4)
	for range 4 {
		h.ack(t, running)
		require.Equal(t, len(order)+2, h.totalDispatched(), "a release admits exactly one turn")
		for _, reqs := range h.dispatched {
			for _, req := range reqs {
				if !seen[req] {
					seen[req] = true
					running = req
				}
			}
		}
		order = append(order, running.Job.GetMetadata().GetTarget().GetActor().GetId())
	}
	assert.Equal(t, []string{"a-1", "b-0", "a-2", "b-1"}, order)
}

func TestDispatcher_LearnedOwnerWithAFreeSlotTakesTheMovedTurnsAtOnce(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5, 1)

	// wf-held holds sidecar 0's one slot and wf-a waits for it, both learned.
	h.handle(h.turn("wf-held", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	require.Len(t, h.dispatched[0], 1)
	require.Equal(t, 1, h.d.pending[testWorkflowType].len())

	// Sidecar 1 hands another turn of wf-a back: placement moved wf-a to
	// sidecar 2, which is idle.
	timer := &schedulerv1pb.ActorReminderRef{ActorType: testWorkflowType, ActorId: "wf-a", Name: "timer-1"}
	h.addStreamFor(t, 1, addr(1), &schedulerv1pb.WatchJobsRequestInitial{
		ActorTypes:        []string{testWorkflowType, testActorType},
		InflightReminders: []*schedulerv1pb.ActorReminderRef{timer},
		PullSlots:         []*schedulerv1pb.PullSlots{{ActorType: testWorkflowType, Free: 5}},
	})
	h.d.HandleResult(&loops.PullResult{
		Namespace: "default", AppID: testAppID, ActorAddress: addr(1),
		Reminder:   timer,
		Status:     schedulerv1pb.WatchJobsRequestResultStatus_REDIRECTED,
		ActorOwner: addr(2),
	})
	require.Len(t, h.dispatched[2], 1, "the new owner's free slot takes the parked turn at once")
	assert.Equal(t, "wf-a", h.dispatched[2][0].Job.GetMetadata().GetTarget().GetActor().GetId())
	assert.NotContains(t, h.d.pending, testWorkflowType)
	assert.Len(t, h.dispatched[0], 1)
}

func TestDispatcher_GateReleaseTakesAParkedTurnWhoseOwnerIsFree(t *testing.T) {
	t.Parallel()
	owners := map[string]int{"busy": 0, "a": 0, "gated": 1}
	h := newOwnerHarness(t, owners, 1, 1)
	h.gates[testWorkflowType+":gated"] = &gate{limit: 1, current: 1}
	h.handle(h.turn("busy", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.handle(h.turn("a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.d.Drain()

	gated := h.turn("gated", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	gated.Job.Metadata.ConcurrencyKey = new("gated")
	h.handle(gated)
	require.Equal(t, 2, h.d.pending[testWorkflowType].len())

	h.gates[testWorkflowType+":gated"].current = 0
	h.d.DrainReleased()
	require.Len(t, h.dispatched[1], 1)
	assert.Same(t, gated, h.dispatched[1][0])
}
