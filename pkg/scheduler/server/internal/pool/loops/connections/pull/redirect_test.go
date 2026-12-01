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

package pull

import (
	"strconv"
	"testing"

	"github.com/diagridio/go-etcd-cron/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/serialize"
)

// newRedirectHarness is newOwnerHarness with no told owner: the scheduler
// does not serve placement, so owners are only learned from sidecars.
func newRedirectHarness(t *testing.T, slots ...uint32) *harness {
	t.Helper()
	return newOwnerHarness(t, map[string]int{}, slots...)
}

// turnNamed is turn with the reminder name, for a workflow's later turns.
func (h *harness) turnNamed(instanceID, name string) *loops.TriggerRequest {
	req := &loops.TriggerRequest{Job: &internalsv1pb.JobEvent{
		Key:  serialize.ActorReminderKey("default", testWorkflowType, instanceID, name),
		Name: name,
		Metadata: &schedulerv1pb.JobMetadata{
			Namespace: "default",
			AppId:     testAppID,
			Pull:      new(true),
			Priority:  &schedulerv1pb.JobPriority{Level: schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL.Enum()},
			Target: &schedulerv1pb.JobTargetMetadata{Type: &schedulerv1pb.JobTargetMetadata_Actor{
				Actor: &schedulerv1pb.TargetActorReminder{Type: testWorkflowType, Id: instanceID},
			}},
		},
	}}
	req.ResultFn = func(r api.TriggerResponseResult) { h.results[req] = r }
	return req
}

func (h *harness) turnPool(i int) *pool {
	return h.d.poolOf(testWorkflowType, sidecarOf(i))
}

// redirect answers REDIRECTED for the last turn dispatched to sidecar i,
// naming owner, the way the stream loop does.
func (h *harness) redirect(t *testing.T, i int, owner string) {
	t.Helper()
	last := h.dispatched[i][len(h.dispatched[i])-1]
	last.Redirect(owner)
	h.pump(t)
}

func TestDispatcher_RedirectedTurnGoesToTheOwnerNamed(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	require.Len(t, h.dispatched[1], 1, "the sidecar with the most slots, since no owner is known")
	assert.Equal(t, uint32(4), h.turnPool(1).credit)

	h.redirect(t, 1, addr(0))
	assert.Len(t, h.dispatched[0], 1, "the owner the sidecar named")
	assert.Equal(t, uint32(5), h.turnPool(1).credit, "the redirecting sidecar took no slot")
	assert.Equal(t, uint32(0), h.turnPool(0).credit)
	assert.Empty(t, h.results, "not resolved to the cron")
}

func TestDispatcher_RedirectAfterAReportKeepsTheReportedCredit(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	require.Len(t, h.dispatched[1], 1)
	// Another scheduler's turn took the sidecar's last slot meanwhile, and
	// it reported so before answering this one.
	h.reportTurns(1, 0)
	h.redirect(t, 1, addr(0))
	assert.Equal(t, uint32(0), h.turnPool(1).credit, "the report stands; the dispatch's credit is not added to it")

	// So the next report of one free slot counts as growth and drains.
	h.handle(h.turn("wf-b", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	require.Len(t, h.dispatched[1], 1, "parked: no sidecar has a slot")
	h.reportTurns(1, 1)
	assert.Len(t, h.dispatched[1], 2, "the freed slot takes it")
}

func TestDispatcher_RefusalAfterAReportKeepsTheReportedCredit(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	require.Len(t, h.dispatched[0], 1)
	// The owner refuses at the instant its slot frees: the report of the
	// free slot lands first, on another stream, then the refusal.
	h.reportTurns(0, 1)
	h.dispatched[0][0].Repark()
	h.pump(t)
	assert.Len(t, h.dispatched[0], 2, "the report is fresher than the refusal, so the reparked turn takes the slot it reported")
	assert.Equal(t, uint32(0), h.turnPool(0).credit)
}

func TestDispatcher_CreditGivenBackByARedirectGoesToTheTurnWaitingForIt(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 2)

	// wf-a holds sidecar 0's one slot and wf-b waits for it. Sidecar 1 then
	// fills up, and wf-c, whose owner is unknown, waits ahead of wf-b.
	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	h.handle(h.turn("wf-b", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	h.reportTurns(1, 0)
	h.handle(h.turn("wf-c", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_CRITICAL))
	require.Len(t, h.dispatched[0], 1)
	require.Len(t, h.dispatched[1], 2)

	// Sidecar 0 frees its slot. wf-c, first in line, takes it, and sidecar 0
	// hands it back as not its own. The slot that came back must go to
	// wf-b, which was waiting for exactly that sidecar.
	h.reportTurns(0, 1)
	require.Len(t, h.dispatched[0], 2)
	assert.Equal(t, "wf-c", h.dispatched[0][1].Job.GetMetadata().GetTarget().GetActor().GetId())
	h.redirect(t, 0, addr(1))
	require.Len(t, h.dispatched[0], 3, "the credit a redirect gives back is offered to the turns parked for that sidecar")
	assert.Equal(t, "wf-b", h.dispatched[0][2].Job.GetMetadata().GetTarget().GetActor().GetId())
}

func TestDispatcher_RedirectedTurnWaitsForTheOwnerSlot(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	// The owner's one slot is held by another workflow's turn.
	h.handle(h.turn("wf-held", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	require.Len(t, h.dispatched[0], 1)

	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	assert.Len(t, h.dispatched[0], 1, "parked for the owner's slot, not sent to the full owner")
	assert.Equal(t, uint32(5), h.turnPool(1).credit, "not sent back to the free sidecar either")

	// Another workflow is not held up behind it.
	h.handle(h.turn("wf-b", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	assert.Len(t, h.dispatched[1], 3)

	h.reportTurns(0, 1)
	require.Len(t, h.dispatched[0], 2, "the owner's freed slot takes it")
	assert.Equal(t, "wf-a", h.dispatched[0][1].Job.GetMetadata().GetTarget().GetActor().GetId())
}

func TestDispatcher_LaterTurnOfARedirectedWorkflowGoesStraightToTheOwner(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 2, 5)

	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	require.Len(t, h.dispatched[0], 1)

	h.handle(h.turnNamed("wf-a", "timer-1"))
	assert.Len(t, h.dispatched[0], 2, "the learned owner, without a redirect")
	assert.Len(t, h.dispatched[1], 1)
}

func TestDispatcher_MovedWorkflowIsRedirectedByItsOldOwner(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 2, 5)

	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	require.Len(t, h.dispatched[0], 1)

	// A sidecar joins and placement moves the workflow to it. The learned
	// owner still gets the next turn, and hands it on.
	h.dispatched = append(h.dispatched, nil)
	h.addStreamFor(t, 2, addr(2), &schedulerv1pb.WatchJobsRequestInitial{
		ActorTypes: []string{testWorkflowType, testActorType},
		PullSlots:  []*schedulerv1pb.PullSlots{{ActorType: testWorkflowType, Free: 9}, {ActorType: testActorType, Free: 9}},
	})
	h.handle(h.turnNamed("wf-a", "timer-1"))
	require.Len(t, h.dispatched[0], 2, "the learned owner, not the sidecar with the most slots")
	h.redirect(t, 0, addr(2))
	assert.Len(t, h.dispatched[2], 1, "the new owner the old one named")
	assert.Equal(t, uint32(1), h.turnPool(0).credit, "the old owner took no slot for it, only the first turn's")

	h.handle(h.turnNamed("wf-a", "timer-2"))
	assert.Len(t, h.dispatched[2], 2, "remembered")
	assert.Len(t, h.dispatched[0], 2)

	// The new owner leaves: the learned owner is gone, so any sidecar.
	h.closeStream(t, h.turnPool(2).streams[0])
	h.handle(h.turnNamed("wf-a", "timer-3"))
	assert.Len(t, h.dispatched[1], 2, "the sidecar with the most slots")
}

func TestDispatcher_ParkedTurnAsksAFreeSidecarAfterAJoinWhenItsLearnedOwnerIsFull(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	// wf-a runs on sidecar 0 and wf-b waits for its slot, both learned.
	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	h.handle(h.turn("wf-b", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	require.Len(t, h.dispatched[0], 1)
	require.Len(t, h.dispatched[1], 2)

	// A sidecar joins: placement may have moved wf-b to it, and sidecar 0
	// cannot say so while full, so the turn goes to a free sidecar to ask.
	h.dispatched = append(h.dispatched, nil)
	h.addStreamFor(t, 2, addr(2), &schedulerv1pb.WatchJobsRequestInitial{
		ActorTypes: []string{testWorkflowType, testActorType},
		PullSlots:  []*schedulerv1pb.PullSlots{{ActorType: testWorkflowType, Free: 9}, {ActorType: testActorType, Free: 9}},
	})
	require.Len(t, h.dispatched[2], 1, "the joiner, which has the most slots")
	assert.Equal(t, "wf-b", h.dispatched[2][0].Job.GetMetadata().GetTarget().GetActor().GetId())

	// It did not move: the answer names sidecar 0 again, and the turn waits
	// there without being asked again until the next join or leave.
	h.redirect(t, 2, addr(0))
	assert.Len(t, h.dispatched[2], 1)
	h.d.Drain()
	assert.Len(t, h.dispatched[2], 1, "learned under the current membership, so it waits")
	assert.Len(t, h.dispatched[1], 2)
}

func TestDispatcher_RedirectNamingTheRedirectingSidecarFailsTheFire(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	req := h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(req)
	h.redirect(t, 1, addr(1))
	assert.Equal(t, api.TriggerResponseResult_FAILED, h.resultOf(t, req), "a sidecar that names itself is confused; the failure policy fires it again")
	assert.Len(t, h.dispatched[1], 1)
	assert.Equal(t, uint32(5), h.turnPool(1).credit)
	assert.Empty(t, h.routed, "never regular routing, which would run it without a slot")
}

func TestDispatcher_RedirectBouncingFailsTheFire(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 5, 5)

	req := h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(req)
	first := 0
	if len(h.dispatched[1]) == 1 {
		first = 1
	}
	other := 1 - first
	// Each sidecar names the other, as two stale placement tables would.
	for range maxRedirects {
		h.redirect(t, first, addr(other))
		first, other = other, first
	}
	assert.Empty(t, h.results)
	h.redirect(t, first, addr(other))
	assert.Equal(t, api.TriggerResponseResult_FAILED, h.resultOf(t, req), "past maxRedirects the fire fails for the failure policy to retry")
	assert.Empty(t, h.routed)
	assert.Equal(t, uint32(5), h.turnPool(0).credit)
	assert.Equal(t, uint32(5), h.turnPool(1).credit)
}

func TestDispatcher_RedirectToAnOwnerWithoutSlotsTakesRegularRouting(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	// The owner is not in pull mode, or not connected to this scheduler yet.
	req := h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(req)
	h.redirect(t, 1, "127.0.0.1:9999")
	require.Len(t, h.routed, 1, "as a told owner without slots would")
	assert.Same(t, req.Job, h.routed[0].Job)
	assert.Len(t, h.dispatched[1], 1, "not asked again, which would name the same owner")
	assert.Empty(t, h.results)

	later := h.turnNamed("wf-a", "timer-1")
	h.handle(later)
	require.Len(t, h.routed, 2, "remembered, so no redirect first")
	assert.Same(t, later, h.routed[1])

	// A sidecar of the type left: the owner may be the one, so a free
	// sidecar is asked again.
	h.dispatched = append(h.dispatched, nil)
	idx := h.addStreamFor(t, 2, addr(2), &schedulerv1pb.WatchJobsRequestInitial{
		ActorTypes: []string{testWorkflowType},
		PullSlots:  []*schedulerv1pb.PullSlots{{ActorType: testWorkflowType, Free: 1}},
	})
	h.closeStream(t, idx)
	h.handle(h.turnNamed("wf-a", "timer-2"))
	assert.Len(t, h.dispatched[1], 2)
	assert.Len(t, h.routed, 2)
}

func TestDispatcher_ParkingResetsTheRedirectCount(t *testing.T) {
	t.Parallel()
	// Sidecar 0 owns wf-a and has no free slot.
	h := newRedirectHarness(t, 0, 5)

	req := h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL)
	h.handle(req)
	h.redirect(t, 1, addr(0))
	require.Equal(t, 1, h.d.pending[testWorkflowType].len(), "parked for its owner")

	// Each join asks a free sidecar whether the workflow moved, and each
	// answer names sidecar 0 again. More of them than maxRedirects is not a
	// disagreement between tables.
	for i := range maxRedirects + 1 {
		h.dispatched = append(h.dispatched, nil)
		h.addStreamFor(t, 2+i, addr(2+i), &schedulerv1pb.WatchJobsRequestInitial{
			ActorTypes: []string{testWorkflowType},
			PullSlots:  []*schedulerv1pb.PullSlots{{ActorType: testWorkflowType, Free: 1}},
		})
		require.Len(t, h.dispatched[1], 2+i, "asked through the sidecar with the most slots")
		h.redirect(t, 1, addr(0))
	}
	assert.Empty(t, h.results, "the fire did not fail")
	assert.Equal(t, 1, h.d.pending[testWorkflowType].len())

	h.reportTurns(0, 1)
	assert.Len(t, h.dispatched[0], 1, "the owner's freed slot takes it")
}

func TestDispatcher_RedirectOfAClaimedTurnGivesNoCreditBack(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	// Sidecar 1 reconnects listing the turn as running, so the cron's fire
	// of it goes there without taking a slot.
	turnRef := &schedulerv1pb.ActorReminderRef{ActorType: testWorkflowType, ActorId: "wf-a", Name: "new-event-1"}
	h.addStreamFor(t, 1, addr(1), &schedulerv1pb.WatchJobsRequestInitial{
		ActorTypes:        []string{testWorkflowType, testActorType},
		InflightReminders: []*schedulerv1pb.ActorReminderRef{turnRef},
		PullSlots:         []*schedulerv1pb.PullSlots{{ActorType: testWorkflowType, Free: 5}},
	})
	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	require.Len(t, h.dispatched[1], 1)
	require.Equal(t, uint32(5), h.turnPool(1).credit, "a claimed turn takes no slot")

	// Placement moved the workflow meanwhile.
	h.redirect(t, 1, addr(0))
	assert.Equal(t, uint32(5), h.turnPool(1).credit, "no credit back for a slot it never took")
	assert.Len(t, h.dispatched[0], 1)
}

func TestDispatcher_JoinOfAnotherTypeDoesNotAskTheOwnerAgain(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	// wf-a runs on sidecar 0 and wf-b waits for its slot, both learned.
	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	h.handle(h.turn("wf-b", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	h.redirect(t, 1, addr(0))
	require.Len(t, h.dispatched[1], 2)

	// A sidecar joins with activity slots only: it cannot own a workflow.
	h.dispatched = append(h.dispatched, nil)
	h.addStream(t, 2, 9)
	assert.Len(t, h.dispatched[1], 2, "wf-b waits for its owner without being asked again")
	assert.Empty(t, h.dispatched[2])
}

func TestDispatcher_LearnedOwnersAtTheBoundForgetTheOneUsedLongestAgo(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	for i := range maxLearned {
		h.d.learn(testWorkflowType, "wf-"+strconv.Itoa(i), addr(0))
	}
	// wf-0 is used, so wf-1 is now the one used longest ago.
	h.d.ownerOf(h.turnNamed("wf-0", "timer-1"))

	h.d.learn(testWorkflowType, "wf-new", addr(0))
	assert.Len(t, h.d.learned, maxLearned)
	assert.Equal(t, maxLearned, h.d.recent.Len())
	assert.Contains(t, h.d.learned, ownerKey{actorType: testWorkflowType, actorID: "wf-0"})
	assert.Contains(t, h.d.learned, ownerKey{actorType: testWorkflowType, actorID: "wf-new"})
	assert.NotContains(t, h.d.learned, ownerKey{actorType: testWorkflowType, actorID: "wf-1"})
}

func TestDispatcher_RedirectOfAClaimedTurnIsRemembered(t *testing.T) {
	t.Parallel()
	turnRef := &schedulerv1pb.ActorReminderRef{ActorType: testWorkflowType, ActorId: "wf-a", Name: "new-event-1"}
	for name, tc := range map[string]struct {
		owner string
		want  int
	}{
		"the owner named":               {owner: addr(0), want: 0},
		"not the sidecar naming itself": {owner: addr(1), want: 1},
		"not an empty owner":            {owner: "", want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newRedirectHarness(t, 1, 5)

			// Sidecar 1 reconnects listing the turn as running, then answers
			// REDIRECTED for it before the cron fires it again.
			h.addStreamFor(t, 1, addr(1), &schedulerv1pb.WatchJobsRequestInitial{
				ActorTypes:        []string{testWorkflowType, testActorType},
				InflightReminders: []*schedulerv1pb.ActorReminderRef{turnRef},
				PullSlots:         []*schedulerv1pb.PullSlots{{ActorType: testWorkflowType, Free: 5}},
			})
			require.Contains(t, h.d.claims, serialize.ActorReminderKey("default", testWorkflowType, "wf-a", "new-event-1"))
			h.d.HandleResult(&loops.PullResult{
				Namespace: "default", AppID: testAppID, ActorAddress: addr(1),
				Reminder:   turnRef,
				Status:     schedulerv1pb.WatchJobsRequestResultStatus_REDIRECTED,
				ActorOwner: tc.owner,
			})
			assert.Empty(t, h.d.claims)

			h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
			assert.Len(t, h.dispatched[tc.want], 1)
			assert.Len(t, h.dispatched[1-tc.want], 0)
		})
	}
}

func TestDispatcher_RedirectByReference(t *testing.T) {
	t.Parallel()
	h := newRedirectHarness(t, 1, 5)

	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	require.Len(t, h.dispatched[1], 1)

	h.d.HandleResult(&loops.PullResult{
		Namespace: "default", AppID: testAppID, ActorAddress: addr(1),
		Reminder:   &schedulerv1pb.ActorReminderRef{ActorType: testWorkflowType, ActorId: "wf-a", Name: "new-event-1"},
		Status:     schedulerv1pb.WatchJobsRequestResultStatus_REDIRECTED,
		ActorOwner: addr(0),
	})
	h.pump(t)
	assert.Len(t, h.dispatched[0], 1)
	assert.Equal(t, uint32(5), h.turnPool(1).credit)
}

func TestDispatcher_SidecarAnswerWinsOverTheToldOwner(t *testing.T) {
	t.Parallel()
	h := newOwnerHarness(t, map[string]int{"wf-a": 0}, 2, 5)

	h.handle(h.turn("wf-a", schedulerv1pb.PriorityLevel_PRIORITY_LEVEL_NORMAL))
	require.Len(t, h.dispatched[0], 1)

	// This scheduler's own table lags the one the sidecars run by.
	h.redirect(t, 0, addr(1))
	assert.Len(t, h.dispatched[1], 1, "the sidecar answered from the table it runs by")
	assert.Len(t, h.dispatched[0], 1)

	h.handle(h.turnNamed("wf-a", "timer-1"))
	assert.Len(t, h.dispatched[1], 2, "remembered over the told owner")
}
