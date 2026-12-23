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
	"hash/fnv"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"

	"github.com/dapr/dapr/pkg/actors"
	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wfstate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/durabletask-go/backend"
)

const (
	// orphanFirstCheck is how long after a waiter is orphaned it is first
	// checked: long enough for a report sent at the same time to be written.
	orphanFirstCheck = time.Second
	// orphanMaxInterval caps the doubling interval of an orphan's checks
	// while it has no open nudge stream.
	orphanMaxInterval = 30 * time.Second
	// streamCheckInterval spaces an orphan's checks while its nudge stream
	// is open, which brings every report: the checks are a safety net.
	streamCheckInterval = 5 * time.Minute
	// sweepAge and sweepInterval: a waiter that was never seen orphaned is
	// still checked every sweepInterval once it is sweepAge old. Placement
	// reports a moved key to this daprd before any other daprd routes by the
	// new table, but a daprd that lost placement for a while can miss the
	// table in which its key was elsewhere.
	sweepAge      = 10 * time.Minute
	sweepInterval = 10 * time.Minute
	// rowClockSkew: a report row written this long before a dispatch cannot
	// be that dispatch's result, whatever the clocks of the daprd that wrote
	// it and of this daprd.
	rowClockSkew = 30 * time.Second
	// orphanCheckConcurrency bounds the checks in flight at once.
	orphanCheckConcurrency = 16
	// orphanCheckTimeout bounds one check.
	orphanCheckTimeout = 30 * time.Second
	// haltNudgePace spaces the opening of the nudge streams of waiters
	// orphaned together, by a placement change or HaltAll: 500 a second.
	// A waiter whose key is elsewhere at registration opens its stream at
	// once, as a daprd of release 1.19 opens its result watch there.
	haltNudgePace = 2 * time.Millisecond
	// purgeRowPace paces a purge's reads of report rows.
	purgeRowPace = 10 * time.Millisecond
	// takenTimeout bounds the call that tells a key's owner that a result
	// was taken from the row.
	takenTimeout = 10 * time.Second
	// streamHold bounds how long a dispatch whose key's owner is another
	// daprd holds its work item until its nudge stream is open (see hold).
	// An owner that predates nudge streams never says so.
	streamHold   = 2 * time.Second
	metadataTrue = "true"
)

// orphans finds the results of this daprd's activity dispatches that a
// forward cannot bring to their waiter.
//
// A result reported to another daprd is forwarded to the executor actor at
// the owner of the activity's key, which delivers it into the waiter there.
// When the waiter is not on that owner, the owner writes the result as a
// report row in the activity actor's state (see executor.completeUnwaited).
// A waiter is orphaned when its key's owner is, or was, another daprd: at
// registration, at a placement change that moved the key, and when this
// daprd lost its placement connection (HaltAll), after which the key can map
// back here before this daprd ever sees it elsewhere. An orphaned waiter
// reads its key's row from its own app's state, first one second after it
// was orphaned and then at doubling intervals up to orphanMaxInterval, while
// it has no nudge stream open. A nudge stream to the key's owner, opened when
// the waiter is orphaned, brings each report written there as it is written,
// which is delivered at once; while it is open, the waiter reads its row once
// at every hello of the stream, and otherwise only every streamCheckInterval,
// as a safety net. A waiter that never looked orphaned is still read every
// sweepInterval once it is sweepAge old.
//
// The row's result is delivered into the waiter, where the engine checks its
// completion token as for any delivery, and the activity actor publishes it
// to the workflow as usual. The engine takes a result with no token for
// whichever dispatch of the key waits, so the owner writes no such result to
// a row: it pushes it on the nudge streams attached as it comes, and records
// a refusal with no token and no result (see executor.completeTokenless). A
// dispatch whose key's owner is elsewhere as it registers holds its work item
// until its nudge stream is open and it has read its row (see hold), so that
// its worker's result finds the stream attached; the refusals with no token
// that the row held then, or that came with a result pushed to it, are not
// its own. Any other one fails its wait, so that the activity runs again: the
// result may have reached the owner while the dispatch's stream was not
// attached. A refusal of the dispatch's own report fails its wait too (see
// failWait). A dispatch removes
// from the row the report it took, the refusal it failed on, and what
// predates it (see Prune); a report the engine discarded, or one saved since
// the dispatch and not taken, stays for the dispatch it is for, until the
// row expires or the workflow is purged. The owner keeps a copy of each
// result for a waiter of an older daprd; a dispatch that took its report, if
// the report has a completion token, tells it, which drops the copy (see
// tookReport).
type orphans struct {
	actors            actors.Interface
	executorActorType string
	pending           *pending.Pending
	reports           *report.Store

	// lock guards items and what they hold. Nothing calls into the pending
	// map or an executor actor while holding it: a pending cond takes it
	// (see waitsFor), under the pending map's lock.
	lock  sync.Mutex
	items map[string]*orphanItem
	wake  chan struct{}
	// runCtx is the context of run, which nudge streams live under; nil
	// before run starts.
	runCtx context.Context
	// pace spaces the opening of nudge streams of waiters orphaned together.
	pace pacer

	// now is the clock; replaced in tests.
	now func() time.Time
}

// orphanSkew is rowClockSkew, which an integration test can shorten with
// DAPR_WORKFLOW_TEST_ROW_CLOCK_SKEW (test only, not a supported setting).
var orphanSkew = sync.OnceValue(func() time.Duration {
	return common.EnvDurationOr("DAPR_WORKFLOW_TEST_ROW_CLOCK_SKEW", rowClockSkew)
})

type orphanItem struct {
	wi  *backend.ActivityWorkItem
	key string
	// dispatched is when the engine took the dispatch's work item (see
	// started), in Unix nanoseconds; until then, when it was tracked.
	// Atomic: predates reads it under the pending map's lock alone.
	dispatched atomic.Int64
	// token is the completion token of the dispatch, once its work item went
	// to a worker of this daprd; see dispatchedToken. tokenUnknown: two
	// tokens came for it, so its own is not known. Guarded by lock.
	token        string
	tokenUnknown bool
	orphaned     bool
	next         time.Time
	interval     time.Duration
	checking     bool
	// recheck asks for a check as soon as the one running ends.
	recheck bool
	// started: the engine took the dispatch's work item (see started).
	started bool
	// streamOpen: the nudge stream is open to an owner that writes report
	// rows, which has said so; see executor.MetadataNudgeOpen.
	streamOpen bool
	stopNudge  context.CancelFunc
	// replaced is the dispatch of the key that this one replaced, whose
	// waiter waits until the engine takes this one's work item and registers
	// its waiter in its place (see started): one that never goes to the
	// engine leaves the key to it again (see untrack). Until then it is still
	// delivered to (see live).
	replaced *orphanItem
	// rejected holds the reports of the key's row that the engine discarded
	// for this dispatch, which it is not given again.
	rejected map[reportID]struct{}
	// holding: the work item waits until the nudge stream is open (see
	// hold); held is closed once a check has read the row after the stream
	// opened. known holds the times of the refusals with no token that are
	// not this dispatch's: those in the row as it held its work item, and
	// those of the results with no token pushed to it.
	holding bool
	held    chan struct{}
	known   map[int64]struct{}
	// missSeen holds when this dispatch first found each refusal with no
	// token that it does not know, which it fails on only missGrace later
	// (see missPending); missCheck is when it checks again for one.
	missSeen  map[int64]time.Time
	missCheck time.Time
	// legacyHold is when this daprd may next claim from, or watch, the key's
	// owner as a daprd that predates report rows, after it gave such an
	// owner back something that was not its own; legacyBackoff the hold it
	// set, doubled at each give-back.
	legacyHold    time.Time
	legacyBackoff time.Duration
}

func newOrphans(a actors.Interface, executorActorType string, p *pending.Pending, reports *report.Store) *orphans {
	return &orphans{
		actors:            a,
		executorActorType: executorActorType,
		pending:           p,
		reports:           reports,
		items:             make(map[string]*orphanItem),
		wake:              make(chan struct{}, 1),
		now:               time.Now,
	}
}

// dispatchedAt is when item's dispatch went out; see orphanItem.dispatched.
func (i *orphanItem) dispatchedAt() time.Time {
	return time.Unix(0, i.dispatched.Load())
}

func orphanKey(wi *backend.ActivityWorkItem) string {
	return common.ActivityActorID(string(wi.InstanceID), wi.NewEvent.GetEventId())
}

// track records a dispatch, before its waiter registers. A dispatch of the
// same key replaces an older one, whose waiter its registration replaces,
// once the engine takes its work item (see started).
func (o *orphans) track(wi *backend.ActivityWorkItem) {
	key := orphanKey(wi)
	now := o.now()
	o.lock.Lock()
	defer o.lock.Unlock()
	item := &orphanItem{
		wi:       wi,
		key:      key,
		next:     now.Add(sweepAge),
		replaced: o.items[key],
		held:     make(chan struct{}),
	}
	item.dispatched.Store(now.UnixNano())
	o.items[key] = item
}

// findLocked returns the item of wi among the dispatch of key and those it
// replaced, and the item that replaced it (nil for the key's own).
func (o *orphans) findLocked(key string, wi *backend.ActivityWorkItem) (item, by *orphanItem) {
	for it := o.items[key]; it != nil; by, it = it, it.replaced {
		if it.wi == wi {
			return it, by
		}
	}
	return nil, nil
}

// started stamps the dispatch of wi as the engine takes its work item, which
// can be long after it was tracked: the work item waits for a free activity
// slot. A report received while it waited is an earlier dispatch's. The
// engine registers its waiter next, in place of the waiter of the dispatches
// of its key that it replaced: those are done with, and their nudge streams
// end. Until now they were still delivered to.
func (o *orphans) started(wi *backend.ActivityWorkItem) {
	o.lock.Lock()
	defer o.lock.Unlock()
	item, _ := o.findLocked(orphanKey(wi), wi)
	if item == nil {
		return
	}
	item.dispatched.Store(o.now().UnixNano())
	item.started = true
	for r := item.replaced; r != nil; r = r.replaced {
		if r.stopNudge != nil {
			r.stopNudge()
		}
	}
	item.replaced = nil
	if item.orphaned {
		o.startNudgeLocked(item, false)
	}
}

// dispatchOf returns the dispatch of key that this daprd tracks, for the
// waiter registering now: a dispatch is tracked before its work item goes to
// the engine, which takes it (see started) and then registers the waiter. A
// later dispatch of the key can be tracked meanwhile, its work item not yet
// taken: the waiter is the one taken's, of which a key has at most one, as
// started ends the ones before. nil when none is tracked.
func (o *orphans) dispatchOf(key string) any {
	o.lock.Lock()
	defer o.lock.Unlock()
	if item := o.takenLocked(key); item != nil {
		return item
	}
	return nil
}

// takenLocked returns the dispatch of key whose work item the engine took,
// else the newest one tracked, or nil.
func (o *orphans) takenLocked(key string) *orphanItem {
	head := o.items[key]
	for it := head; it != nil; it = it.replaced {
		if it.started {
			return it
		}
	}
	return head
}

// predates reports whether an activity result received at received predates
// dispatch, which a waiter was registered for (see dispatchOf), by more than
// the clock skew allowed: it is an earlier dispatch's, as for a report in the
// row. A waiter registered for no dispatch of this daprd's takes it. It runs
// under the pending map's lock, and takes no lock: a dispatch's time is set
// before it is tracked.
func (o *orphans) predates(dispatch any, received time.Time) bool {
	item, ok := dispatch.(*orphanItem)
	return ok && received.Before(item.dispatchedAt().Add(-orphanSkew()))
}

// waitsFor returns the pending cond for a waiter of item: one registered for
// item, or, registered for no dispatch, while item is the dispatch of its key.
func (o *orphans) waitsFor(item *orphanItem) func(any) bool {
	return func(dispatch any) bool {
		if dispatch != nil {
			return dispatch == item
		}
		return o.tracked(item)
	}
}

// untrack forgets a dispatch once its work item has completed or been
// abandoned. One whose work item never went to the engine leaves its key to
// the dispatch it replaced, whose waiter still waits: orphaned too if it
// was, and read at once, as it was not checked while it was replaced.
func (o *orphans) untrack(wi *backend.ActivityWorkItem) {
	key := orphanKey(wi)
	o.lock.Lock()
	item, by := o.findLocked(key, wi)
	if item == nil {
		o.lock.Unlock()
		return
	}
	if item.stopNudge != nil {
		item.stopNudge()
	}
	var restored bool
	switch {
	case by != nil:
		by.replaced = item.replaced
	case item.replaced != nil:
		o.items[key] = item.replaced
		if item.orphaned {
			o.markOrphanedLocked(item.replaced, false)
		}
		o.checkSoonLocked(item.replaced)
		restored = true
	default:
		delete(o.items, key)
	}
	item.replaced = nil
	o.lock.Unlock()
	if restored {
		o.wakeUp()
	}
}

func (o *orphans) tracked(item *orphanItem) bool {
	o.lock.Lock()
	defer o.lock.Unlock()
	return o.items[item.key] == item
}

// live reports whether item is the dispatch of its key, or one that a later
// dispatch replaced whose waiter still waits (see started).
func (o *orphans) live(item *orphanItem) bool {
	o.lock.Lock()
	defer o.lock.Unlock()
	return o.liveLocked(item)
}

func (o *orphans) liveLocked(item *orphanItem) bool {
	it, _ := o.findLocked(item.key, item.wi)
	return it == item
}

// markOrphaned marks the waiter of key orphaned as it registers for
// dispatch (see dispatchOf), its key's owner being another daprd, and opens
// its nudge stream at once; see orphans.
func (o *orphans) markOrphaned(key string, dispatch any) {
	o.lock.Lock()
	defer o.lock.Unlock()
	item, _ := dispatch.(*orphanItem)
	if item == nil || !o.liveLocked(item) {
		item = o.items[key]
	}
	if o.markOrphanedLocked(item, false) {
		// Counted once, at registration, where a waiter whose key is here
		// counts wait_local instead.
		diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(context.Background(), executor.TaskTypeActivity, diag.CompletionRouteWaitOrphan)
	}
}

// markAllOrphaned marks every tracked waiter orphaned, when this daprd lost
// its placement connection.
func (o *orphans) markAllOrphaned() {
	o.lock.Lock()
	defer o.lock.Unlock()
	for _, head := range o.items {
		for item := head; item != nil; item = item.replaced {
			o.markOrphanedLocked(item, true)
		}
	}
}

// scan marks orphaned the waiters whose key this daprd no longer hosts.
func (o *orphans) scan(hosted func(*actorsapi.LookupActorRequest) bool) {
	o.lock.Lock()
	defer o.lock.Unlock()
	for key, head := range o.items {
		if hosted(&actorsapi.LookupActorRequest{ActorType: o.executorActorType, ActorID: key}) {
			continue
		}
		for item := head; item != nil; item = item.replaced {
			o.markOrphanedLocked(item, true)
		}
	}
}

// markOrphanedLocked marks item orphaned and opens its nudge stream: paced,
// for waiters orphaned together.
func (o *orphans) markOrphanedLocked(item *orphanItem, paced bool) bool {
	if item == nil || item.orphaned {
		return false
	}
	item.orphaned = true
	item.interval = orphanFirstCheck
	item.next = o.now().Add(orphanFirstCheck)
	o.startNudgeLocked(item, paced)
	return true
}

// startNudgeLocked opens item's nudge stream, unless it has one or run has
// not started; run's checks open it then. A dispatch whose work item the
// engine has not taken opens none until it does (see started): it has no
// waiter yet.
func (o *orphans) startNudgeLocked(item *orphanItem, paced bool) {
	if o.runCtx == nil || item.stopNudge != nil || !item.started {
		return
	}
	nctx, cancel := context.WithCancel(o.runCtx)
	item.stopNudge = cancel
	go o.nudge(nctx, item, paced)
}

// run checks due waiters until ctx ends.
func (o *orphans) run(ctx context.Context) {
	o.lock.Lock()
	o.runCtx = ctx
	o.lock.Unlock()

	sem := make(chan struct{}, orphanCheckConcurrency)
	ticker := time.NewTicker(orphanFirstCheck / 2)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-o.wake:
		}
		for _, item := range o.due() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func(item *orphanItem) {
				defer func() { <-sem }()
				o.check(ctx, item)
			}(item)
		}
	}
}

// due takes the waiters whose check is due, marking them checking. An
// orphaned waiter marked before run started opens its nudge stream here.
func (o *orphans) due() []*orphanItem {
	now := o.now()
	o.lock.Lock()
	defer o.lock.Unlock()
	var due []*orphanItem
	for _, head := range o.items {
		// A dispatch that a later one replaced is checked too while its
		// waiter waits (see started).
		for item := head; item != nil; item = item.replaced {
			if item.checking || now.Before(item.next) {
				continue
			}
			item.checking = true
			if item.orphaned {
				o.startNudgeLocked(item, true)
			}
			due = append(due, item)
		}
	}
	return due
}

// check reads the report row of item's key and delivers its reports to
// item's waiter, then fails the wait on the refusal of the dispatch's own
// report (see failWait), then claims a result parked by a daprd that predates
// report rows. A dispatch changes its row only to remove the report it took,
// the refusal it failed on, and the reports and refusals that predate it
// (see Prune), which are earlier dispatches'. A report the engine rejected,
// or one saved since the dispatch that it did not take, stays for the
// dispatch whose report it is, and a check of a dispatch that has settled or
// been replaced changes nothing.
func (o *orphans) check(ctx context.Context, item *orphanItem) {
	defer o.reschedule(item)
	if !o.live(item) {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, orphanCheckTimeout)
	defer cancel()

	o.lock.Lock()
	afterHello := item.streamOpen
	o.lock.Unlock()
	row, _, err := o.reports.Load(ctx, item.key)
	if err != nil {
		log.Debugf("Failed to read the report row of activity '%s'; reading it again later: %v", item.key, err)
		return
	}
	// While the work item is held, no refusal is the dispatch's own: its
	// worker has not run.
	holding := o.heldRead(item, row, afterHello)
	if row != nil {
		// What predates the dispatch is earlier dispatches'. It goes at once
		// from a crowded row, so that a row they filled makes room for this
		// dispatch's report. A row with room keeps it until it is AbandonAge
		// old: an earlier dispatch on another daprd may not have read it yet.
		before := item.dispatchedAt().Add(-orphanSkew())
		if abandoned := o.now().Add(-report.AbandonAge); !row.Crowded() && abandoned.Before(before) {
			before = abandoned
		}
		if slices.ContainsFunc(row.Reports, func(r report.Report) bool { return r.SavedAt().Before(before) }) ||
			slices.ContainsFunc(row.Refusals, func(r report.Refusal) bool { return r.At.Before(before) }) {
			if err := o.reports.Prune(ctx, item.key, before); err != nil {
				log.Debugf("Failed to prune the report row of activity '%s': %v", item.key, err)
			}
		}
		// Newest first. A report saved before the dispatch is another
		// dispatch's.
		for _, r := range slices.Backward(row.Reports) {
			if o.skipReport(item, r) {
				continue
			}
			rowOwner := o.ownerWritesRows(item)
			taken, settled, rejected := o.deliver(item, r.Response)
			if taken {
				log.Debugf("Activity '%s' took its result from a report row", item.key)
				diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, executor.TaskTypeActivity, diag.CompletionRouteOrphanReport)
				o.tookReport(ctx, item, r, rowOwner)
				return
			}
			if settled {
				return
			}
			if rejected {
				o.rejectedReport(item, r)
			}
		}
		if r, ok := o.ownRefusal(item, row.Refusals); ok && !holding && !o.missPending(item, r) {
			o.failWait(ctx, item, r)
			return
		}
	}

	if !o.mayClaim(item) {
		return
	}
	o.claimed(ctx, item)
}

// ownRefusal returns the refusal of item's key's row that belongs to item's
// dispatch: the one that carries its completion token, when both are known;
// otherwise, as for a report, one made since the dispatch. A refusal that
// carries another dispatch's token is never item's, so a later dispatch does
// not fail on an earlier one's late report. A refusal with no token, which
// the owner records for every result with no token that no waiter there
// took (see report.SaveMiss), is item's unless item knows it is not (see
// orphanItem.known), or item's key never left this daprd: its results reach
// its waiter here, and never miss it.
func (o *orphans) ownRefusal(item *orphanItem, refusals []report.Refusal) (report.Refusal, bool) {
	o.lock.Lock()
	defer o.lock.Unlock()
	for _, r := range slices.Backward(refusals) {
		switch {
		case r.At.Before(item.dispatchedAt().Add(-orphanSkew())):
		case r.Token == "":
			if _, ok := item.known[r.At.UnixMilli()]; !ok && item.orphaned {
				return r, true
			}
		case item.token == "" || r.Token == report.RefusalToken(item.token):
			return r, true
		}
	}
	return report.Refusal{}, false
}

// missGrace is how long a dispatch waits, after it first finds a refusal with
// no token that it does not know, before it fails its wait on it: the key's
// owner pushes the result right after it records the refusal (see
// executor.completeTokenless), so a read of the row can come between the two.
const missGrace = 2 * time.Second

// missPending reports whether item waits before it fails its wait on
// refusal, a refusal with no token that it first found less than missGrace
// ago. Its push, if one comes, makes it known (see tokenlessPushed); item is
// checked again once missGrace has passed.
func (o *orphans) missPending(item *orphanItem, refusal report.Refusal) bool {
	if refusal.Token != "" {
		return false
	}
	o.lock.Lock()
	defer o.lock.Unlock()
	now := o.now()
	ms := refusal.At.UnixMilli()
	seen, ok := item.missSeen[ms]
	if !ok {
		if len(item.missSeen) >= maxKnown {
			return false
		}
		if item.missSeen == nil {
			item.missSeen = make(map[int64]time.Time)
		}
		item.missSeen[ms] = now
		seen = now
	}
	due := seen.Add(missGrace)
	if !now.Before(due) {
		return false
	}
	if item.missCheck.IsZero() || due.Before(item.missCheck) {
		item.missCheck = due
	}
	return true
}

// failWait fails the wait of item's dispatch on refusal, so that the activity
// runs again: its report did not fit beside the reports its key's row holds,
// or, with no token, a result with no completion token reached the key's
// owner, which item may have missed. No waiting dispatch may depend on its
// worker to send the report again. The engine abandons the work item, and
// the activity runs again. The refusal goes, so that the dispatch that runs
// it again does not fail on it too.
func (o *orphans) failWait(ctx context.Context, item *orphanItem, refusal report.Refusal) {
	if !o.live(item) {
		return
	}
	// Before its waiter registers, the refusal stays for a later check.
	if !o.pending.CancelIf(executor.PendingKey(executor.TaskTypeActivity, item.key), o.waitsFor(item)) {
		return
	}
	if refusal.Token == "" {
		log.Warnf("A result of activity '%s' with no completion token reached the owner of its key while its dispatch was not listening: failed its wait so that it runs again", item.key)
		diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(ctx, executor.TaskTypeActivity, diag.CompletionRouteOrphanMissed)
	} else {
		log.Warnf("A report of activity '%s' did not fit its report row: failed its wait so that it runs again", item.key)
	}
	if err := o.reports.RemoveRefusal(ctx, item.key, refusal); err != nil {
		log.Debugf("Failed to remove a refusal from the report row of activity '%s': %v", item.key, err)
	}
}

// heldRead records what a read of item's key's row found while item holds
// its work item (see hold): the refusals with no token it held are not
// item's. A read after the stream opened releases the hold. It reports
// whether item holds its work item.
func (o *orphans) heldRead(item *orphanItem, row *report.Row, afterHello bool) bool {
	o.lock.Lock()
	defer o.lock.Unlock()
	if !item.holding {
		return false
	}
	if row != nil {
		for _, r := range row.Refusals {
			if r.Token == "" {
				o.knownLocked(item, r.At.UnixMilli())
			}
		}
	}
	if afterHello {
		select {
		case <-item.held:
		default:
			close(item.held)
		}
	}
	return true
}

// knownLocked records that the refusal with no token made at ms is not
// item's. Must be called with lock held.
func (o *orphans) knownLocked(item *orphanItem, ms int64) {
	if item.known == nil {
		item.known = make(map[int64]struct{})
	}
	if len(item.known) < maxKnown {
		item.known[ms] = struct{}{}
	}
}

// maxKnown bounds the refusals with no token a dispatch knows are not its
// own; a row keeps at most report's maxRefusals.
const maxKnown = 64

// hold holds the work item of dispatch, whose key's owner is another daprd
// as its waiter registers (see markOrphaned), until its nudge stream is open
// and a check has read the row since, for at most streamHold: the engine
// sends the work item to a worker once its waiter has registered. A result
// with no completion token is pushed only to the streams attached as it
// comes (see executor.completeTokenless), so a worker's result does not beat
// its dispatch's stream, which would make the activity run again. What the
// row holds then is not the dispatch's, whose worker has not run. A stream
// that does not open in time, as to an owner that predates nudge streams,
// has the row read here instead.
func (o *orphans) hold(ctx context.Context, dispatch any) {
	item, _ := dispatch.(*orphanItem)
	if item == nil {
		return
	}
	o.lock.Lock()
	if !item.orphaned || item.stopNudge == nil || !o.liveLocked(item) {
		o.lock.Unlock()
		return
	}
	item.holding = true
	// A check now releases the hold if the stream is open already.
	o.checkSoonLocked(item)
	o.lock.Unlock()
	o.wakeUp()
	defer func() {
		o.lock.Lock()
		item.holding = false
		o.lock.Unlock()
	}()

	timer := time.NewTimer(streamHold)
	defer timer.Stop()
	select {
	case <-item.held:
		return
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	row, _, err := o.reports.Load(ctx, item.key)
	if err != nil {
		log.Debugf("Failed to read the report row of activity '%s' before its dispatch: %v", item.key, err)
		return
	}
	o.heldRead(item, row, false)
}

// dispatchedToken records the completion token of the dispatch of key whose
// work item the engine took (see takenLocked), as it goes to a worker of this
// daprd.
func (o *orphans) dispatchedToken(key, token string) {
	o.lock.Lock()
	defer o.lock.Unlock()
	item := o.takenLocked(key)
	switch {
	case item == nil || item.tokenUnknown:
	case item.token != "" && item.token != token:
		// Two dispatches of key went out since item was tracked, on two
		// work item streams in either order: item's own token is not known,
		// and its refusals are told by time, as a tokenless worker's are.
		item.token, item.tokenUnknown = "", true
	default:
		item.token = token
	}
}

// mayClaim reports whether item's check claims from the key's owner, which
// only an owner that predates report rows needs: item is orphaned (a key
// never seen elsewhere is owned here), its nudge stream has not shown an
// owner of this version, and no give-back holds it off.
func (o *orphans) mayClaim(item *orphanItem) bool {
	o.lock.Lock()
	defer o.lock.Unlock()
	return item.orphaned && !item.streamOpen && !o.now().Before(item.legacyHold)
}

// streamOpened records a hello on item's nudge stream: the stream attached,
// or attached again, to an owner that writes report rows, and item's checks
// slow to streamCheckInterval. Every hello, the first one and each after a
// reconnect by this daprd or by the actor router within one stream call,
// reads the row once at once. The owner pushes only the reports written in
// its executor actor's present activation: a report can have been written
// before that actor was activated, or its push lost as an earlier one
// closed.
func (o *orphans) streamOpened(item *orphanItem) {
	o.lock.Lock()
	item.streamOpen = true
	o.checkSoonLocked(item)
	o.lock.Unlock()
	o.wakeUp()
}

// streamClosed records that item's nudge stream ended: its checks resume at
// orphanFirstCheck, doubling, until a stream opens again. It reports whether
// the stream had been open.
func (o *orphans) streamClosed(item *orphanItem) bool {
	o.lock.Lock()
	defer o.lock.Unlock()
	if !item.streamOpen {
		return false
	}
	item.streamOpen = false
	if o.items[item.key] != item || item.checking {
		return true
	}
	item.interval = orphanFirstCheck
	if at := o.now().Add(orphanFirstCheck); item.next.After(at) {
		item.next = at
	}
	return true
}

// claimed claims a result parked on the key's owner by a daprd that predates
// report rows, and delivers it to item's waiter. An owner of this version
// hands nothing to such a claim. One the waiter does not take was parked for
// a waiter of an older daprd, whose dispatch of the key is another: it is
// given back to the owner, as is a parked cancellation it hands over.
func (o *orphans) claimed(ctx context.Context, item *orphanItem) {
	data, headers, cancelled := o.claim(ctx, item.key)
	switch {
	case cancelled:
		o.giveBack(ctx, item, nil)
	case len(data) > 0:
		o.fromLegacy(ctx, item, data, headers)
	}
}

// fromLegacy delivers a result that an owner predating report rows handed
// over, with its headers, and gives back one the waiter does not take. One
// with no completion token that is a copy is refused (see refuseCopy), and
// not given back, as the engine would take it for this dispatch, as a later
// generation's:
//   - one handed off to that owner (executor.MetadataHandoffs) came long
//     before, from an actor that retired.
//   - one marked forwarded (executor.MetadataForwarded) with no handoffs is
//     the copy that such an owner parks when it delivers a result to a
//     waiter of its own, which took it. No such owner marks a result it
//     received for a waiter elsewhere as forwarded.
func (o *orphans) fromLegacy(ctx context.Context, item *orphanItem, data []byte, headers map[string]*internalsv1pb.ListStringValue) {
	_, handedOff := headers[executor.MetadataHandoffs]
	_, copied := headers[executor.MetadataForwarded]
	if (handedOff || copied) && report.TokenOf(data) == "" {
		o.refuseCopy(item)
		return
	}
	if taken, _, _ := o.deliver(item, data); !taken {
		o.giveBack(ctx, item, data)
	}
}

// refuseCopy fails the wait of item's dispatch on a copy of a result with no
// completion token that an owner predating report rows handed over, which
// it cannot tell is its own, so that the activity runs again: a rerun, never
// an earlier generation's result. While item holds its work item (see hold),
// the copy is not its own, whose worker has not run, and is only dropped.
func (o *orphans) refuseCopy(item *orphanItem) {
	o.lock.Lock()
	holding := item.holding
	o.lock.Unlock()
	if holding || !o.live(item) {
		return
	}
	if !o.pending.CancelIf(executor.PendingKey(executor.TaskTypeActivity, item.key), o.waitsFor(item)) {
		return
	}
	log.Warnf("Activity '%s' was handed a copy of a result with no completion token that its dispatch cannot tell is its own: failed its wait so that it runs again", item.key)
	diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(context.Background(), executor.TaskTypeActivity, diag.CompletionRouteOrphanMissed)
}

// legacyHoldMin and legacyHoldMax bound the hold on claiming from, and
// watching, an owner that predates report rows after item gave it back
// something that was not its own. Such an owner hands over what it holds
// first, so until its own waiter takes it, a claim only takes it again.
const (
	legacyHoldMin = orphanMaxInterval
	legacyHoldMax = sweepInterval
)

// legacyHeld returns how long item still holds off claiming from, and
// watching, an owner that predates report rows.
func (o *orphans) legacyHeld(item *orphanItem) time.Duration {
	o.lock.Lock()
	defer o.lock.Unlock()
	return item.legacyHold.Sub(o.now())
}

// heldLegacy sets item's hold after a give-back, doubling it each time.
func (o *orphans) heldLegacy(item *orphanItem) {
	o.lock.Lock()
	defer o.lock.Unlock()
	item.legacyBackoff = min(max(item.legacyBackoff*2, legacyHoldMin), legacyHoldMax)
	item.legacyHold = o.now().Add(item.legacyBackoff)
}

// giveBack hands a result, or with nil data a cancellation, that this daprd
// took from the key's owner but is not its own, back to the owner, which
// keeps it for its waiter again.
// item then holds off claiming from, and watching, the owner for a while.
func (o *orphans) giveBack(ctx context.Context, item *orphanItem, data []byte) {
	o.heldLegacy(item)
	key := item.key
	router, err := o.actors.Router(ctx)
	if err != nil {
		return
	}
	method := executor.MethodComplete
	if data == nil {
		method = executor.MethodCancel
	}
	req := internalsv1pb.
		NewInternalInvokeRequest(method).
		WithActor(o.executorActorType, key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{executor.MetadataTaskType: {executor.TaskTypeActivity}})
	if data != nil {
		req = req.WithData(data)
	}
	if _, err := router.Call(ctx, req); err != nil {
		log.Warnf("Failed to give a result of activity '%s' back to the owner of its key: %v", key, err)
	}
}

// deliver hands data to item's waiter. taken reports whether the engine took
// it; settled whether item is no longer the waiting dispatch of its key, taken
// or not. A dispatch that settled meanwhile, or was replaced by a newer
// dispatch of the key, is not delivered to.
//
// rejected reports whether item's waiter was there and the engine discarded
// data, as another dispatch's: it never takes the same report.
func (o *orphans) deliver(item *orphanItem, data []byte) (taken, settled, rejected bool) {
	if !o.live(item) {
		return false, true, false
	}
	// Only to item's own waiter: a later dispatch of the key is tracked
	// before its waiter registers, while the earlier one's waits on.
	found, taken := o.pending.DeliverCheckedIf(executor.PendingKey(executor.TaskTypeActivity, item.key), data, o.waitsFor(item))
	settled = taken || !o.live(item)
	return taken, settled, found && !settled
}

// reschedule sets item's next check: doubling while it is orphaned, every
// sweepInterval otherwise.
func (o *orphans) reschedule(item *orphanItem) {
	o.lock.Lock()
	defer o.lock.Unlock()
	item.checking = false
	missCheck := item.missCheck
	item.missCheck = time.Time{}
	defer func() {
		if !missCheck.IsZero() && missCheck.Before(item.next) {
			item.next = missCheck
		}
	}()
	if item.recheck {
		item.recheck = false
		item.interval = orphanFirstCheck
		item.next = o.now()
		return
	}
	switch {
	case item.orphaned && item.streamOpen:
		item.next = o.now().Add(streamCheckInterval)
	case item.orphaned:
		item.interval = min(item.interval*2, orphanMaxInterval)
		item.next = o.now().Add(item.interval)
	default:
		item.next = o.now().Add(sweepInterval)
	}
}

// checkSoon brings item's next check forward to now.
func (o *orphans) checkSoon(item *orphanItem) {
	o.lock.Lock()
	o.checkSoonLocked(item)
	o.lock.Unlock()
	o.wakeUp()
}

func (o *orphans) checkSoonLocked(item *orphanItem) {
	if o.liveLocked(item) {
		item.next = o.now()
		item.interval = orphanFirstCheck
		// A check running now may have read the row before the write
		// that brought this: it checks again when it ends.
		item.recheck = item.checking
	}
}

func (o *orphans) wakeUp() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// claim takes a result parked on the executor actor at the key's owner. It
// asks for a result only: a parked cancellation is a waiter of a daprd that
// predates report rows, which cancels only its own dispatches, never this
// one. An owner of such a daprd ignores the ask and can hand one over:
// cancelled. Not found and any error return nothing: the next check tries
// again. A result comes with the headers it was parked with.
func (o *orphans) claim(ctx context.Context, key string) (data []byte, headers map[string]*internalsv1pb.ListStringValue, cancelled bool) {
	router, err := o.actors.Router(ctx)
	if err != nil {
		return nil, nil, false
	}
	req := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodClaim).
		WithActor(o.executorActorType, key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			executor.MetadataTaskType:    {executor.TaskTypeActivity},
			executor.MetadataClaimResult: {metadataTrue},
		})
	res, err := router.Call(ctx, req)
	switch {
	case err != nil:
		return nil, nil, false
	case res.GetStatus().GetCode() == int32(codes.Aborted):
		return nil, nil, true
	case res.GetStatus().GetCode() != int32(codes.OK):
		return nil, nil, false
	}
	return res.GetMessage().GetData().GetValue(), res.GetHeaders(), false
}

// nudgeRetry bounds the pause before a nudge stream is opened again;
// nudgeReopen is the pause after an open stream ended, as when the key's
// owner retired its executor actor or the key moved, doubling while the
// stream fails to open.
const (
	nudgeRetry  = 30 * time.Second
	nudgeReopen = 50 * time.Millisecond
)

// nudge keeps a nudge stream open to the executor actor at the owner of
// item's key, for as long as ctx lives, and delivers each report written for
// the key as it is written. An owner that predates nudge streams serves the
// stream as a watch for the result, which is delivered. A paced stream waits
// its turn among those of waiters orphaned together.
func (o *orphans) nudge(ctx context.Context, item *orphanItem, paced bool) {
	if paced && !o.pace.wait(ctx, haltNudgePace) {
		return
	}
	pause := nudgeReopen
	for ctx.Err() == nil {
		err := o.watchNudge(ctx, item)
		wasOpen := o.streamClosed(item)
		if ctx.Err() != nil {
			return
		}
		switch {
		case wasOpen:
			pause = nudgeReopen
		case err != nil:
			log.Debugf("Nudge stream for activity '%s' ended: %v", item.key, err)
			pause = min(pause*2, nudgeRetry)
		default:
			// An owner that predates nudge streams answered as to a watch.
			pause = orphanFirstCheck
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(pause, o.legacyHeld(item))):
		}
	}
}

var errNudgeUnexpected = errors.New("unexpected nudge stream response")

func (o *orphans) watchNudge(ctx context.Context, item *orphanItem) error {
	router, err := o.actors.Router(ctx)
	if err != nil {
		return err
	}
	req := internalsv1pb.
		NewInternalInvokeRequest(executor.MethodWatchComplete).
		WithActor(o.executorActorType, item.key).
		WithContentType(invokev1.ProtobufContentType).
		WithMetadata(map[string][]string{
			executor.MetadataTaskType: {executor.TaskTypeActivity},
			executor.MetadataNudge:    {metadataTrue},
		})
	return router.CallStream(ctx, req, func(res *internalsv1pb.InternalInvokeResponse) (bool, error) {
		if res == nil {
			return false, errNudgeUnexpected
		}
		if firstHeader(res, executor.MetadataReportRow) == metadataTrue {
			o.nudged(item, res)
			return false, nil
		}
		if firstHeader(res, executor.MetadataNudgeOpen) == metadataTrue {
			o.streamOpened(item)
			return false, nil
		}
		// An owner that predates nudge streams served a parked result, or a
		// parked cancellation, as to a result watcher. The result is
		// delivered; the stream then ends, and is opened again.
		data := res.GetMessage().GetData().GetValue()
		switch code := res.GetStatus().GetCode(); {
		case code == int32(codes.Aborted):
			o.giveBack(ctx, item, nil)
		case code == int32(codes.OK) && len(data) > 0:
			if t, ok := res.GetHeaders()[executor.MetadataTaskType]; !ok || len(t.GetValues()) == 0 || t.GetValues()[0] == executor.TaskTypeActivity {
				o.fromLegacy(ctx, item, data, res.GetHeaders())
			}
		}
		return true, nil
	})
}

// nudged delivers the report a nudge stream brought, and removes it from its
// row once taken. One the waiter does not take, or a nudge without one, has
// the row read at once: it can hold another report for this dispatch. A
// result with no completion token, which no row holds, is delivered as it
// comes (see executor.completeTokenless): the refusal recorded for it is then
// not this dispatch's (see orphanItem.known), and goes from the row once the
// result is taken.
func (o *orphans) nudged(item *orphanItem, res *internalsv1pb.InternalInvokeResponse) {
	data := res.GetMessage().GetData().GetValue()
	savedMs, err := strconv.ParseInt(firstHeader(res, executor.MetadataSavedMs), 10, 64)
	if len(data) == 0 || err != nil {
		o.checkSoon(item)
		return
	}
	if firstHeader(res, executor.MetadataTokenless) == metadataTrue {
		o.tokenlessPushed(item, data, savedMs)
		return
	}
	r := report.Report{Response: data, SavedMs: savedMs}
	if o.skipReport(item, r) {
		return
	}
	rowOwner := o.ownerWritesRows(item)
	taken, settled, rejected := o.deliver(item, data)
	switch {
	case taken:
		log.Debugf("Activity '%s' took its result from a nudge", item.key)
		diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(context.Background(), executor.TaskTypeActivity, diag.CompletionRouteOrphanPush)
		// The stream ends with the dispatch; the removal outlives it.
		o.lock.Lock()
		rctx := o.runCtx
		o.lock.Unlock()
		ctx, cancel := context.WithTimeout(rctx, orphanCheckTimeout)
		defer cancel()
		o.tookReport(ctx, item, r, rowOwner)
	case !settled:
		if rejected {
			o.rejectedReport(item, r)
		}
		o.checkSoon(item)
	}
}

// tokenlessPushed delivers a result with no completion token that the key's
// owner pushed, received at savedMs, and removes the refusal recorded for it
// from the row once taken. One pushed while item holds its work item (see
// hold) is another dispatch's, as no worker has run item's: it is not
// delivered, and its refusal stays for the dispatch that may have missed it.
func (o *orphans) tokenlessPushed(item *orphanItem, data []byte, savedMs int64) {
	o.lock.Lock()
	o.knownLocked(item, savedMs)
	holding := item.holding
	rctx := o.runCtx
	o.lock.Unlock()
	if holding {
		log.Debugf("Activity '%s' left a result with no completion token pushed before its work item went out", item.key)
		return
	}
	if taken, _, _ := o.deliver(item, data); !taken {
		return
	}
	log.Debugf("Activity '%s' took a result with no completion token from a nudge", item.key)
	diag.DefaultWorkflowMonitoring.WorkflowCompletionRoute(context.Background(), executor.TaskTypeActivity, diag.CompletionRouteOrphanPush)
	ctx, cancel := context.WithTimeout(rctx, orphanCheckTimeout)
	defer cancel()
	if err := o.reports.RemoveRefusal(ctx, item.key, report.Refusal{At: time.UnixMilli(savedMs)}); err != nil {
		log.Debugf("Failed to remove a refusal from the report row of activity '%s': %v", item.key, err)
	}
}

// ownerWritesRows reports whether item's nudge stream is open, so the key's
// owner writes report rows; asked before a delivery, which can end the
// stream with the dispatch.
func (o *orphans) ownerWritesRows(item *orphanItem) bool {
	o.lock.Lock()
	defer o.lock.Unlock()
	return item.streamOpen
}

// tookReport removes a report that item's waiter took from its row. When the
// key's owner writes report rows (rowOwner: item's nudge stream was open as
// the report was delivered), it keeps a copy of each result for a waiter of
// an older daprd: for a report with a completion token, it is told, so that it
// drops the copies of this one (see executor.TakenRequest). An owner of an
// older daprd is not told: it would serve the call on a fresh executor actor,
// which nothing deactivates.
func (o *orphans) tookReport(ctx context.Context, item *orphanItem, r report.Report, rowOwner bool) {
	if err := o.reports.Remove(ctx, item.key, r); err != nil {
		log.Debugf("Failed to remove a taken report from the row of activity '%s': %v", item.key, err)
	}
	req := executor.TakenRequest(o.executorActorType, item.key, r.Response)
	o.lock.Lock()
	rctx := o.runCtx
	o.lock.Unlock()
	if req == nil || !rowOwner || rctx == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(rctx, takenTimeout)
		defer cancel()
		router, err := o.actors.Router(ctx)
		if err == nil {
			_, err = router.Call(ctx, req)
		}
		if err != nil {
			log.Debugf("Failed to tell the owner of activity '%s' that its result was taken from the row; it keeps its copy: %v", item.key, err)
		}
	}()
}

// maxRejected bounds the rejected reports remembered per dispatch; a row
// holds at most four.
const maxRejected = 16

// reportID tells a report apart from the others a key's row holds, or held
// before it was deleted and written again: its save time and a hash of its
// response.
type reportID struct {
	savedMs int64
	sum     uint64
}

func reportIDOf(r report.Report) reportID {
	h := fnv.New64a()
	h.Write(r.Response)
	return reportID{savedMs: r.SavedMs, sum: h.Sum64()}
}

// skipReport reports whether r is not given to item's waiter: it was saved
// before the dispatch, so it is another dispatch's, the engine discarded it
// for this dispatch already, or it has no completion token, which no owner
// of this version writes to a row (see executor.completeTokenless).
func (o *orphans) skipReport(item *orphanItem, r report.Report) bool {
	if r.SavedAt().Before(item.dispatchedAt().Add(-orphanSkew())) || report.TokenOf(r.Response) == "" {
		return true
	}
	o.lock.Lock()
	defer o.lock.Unlock()
	_, ok := item.rejected[reportIDOf(r)]
	return ok
}

// rejectedReport remembers that the engine discarded r, as another
// dispatch's.
func (o *orphans) rejectedReport(item *orphanItem, r report.Report) {
	o.lock.Lock()
	defer o.lock.Unlock()
	if item.rejected == nil {
		item.rejected = make(map[reportID]struct{})
	}
	if len(item.rejected) < maxRejected {
		item.rejected[reportIDOf(r)] = struct{}{}
	}
}

func firstHeader(res *internalsv1pb.InternalInvokeResponse, name string) string {
	if v := res.GetHeaders()[name].GetValues(); len(v) > 0 {
		return v[0]
	}
	return ""
}

// rowPurges deletes the report rows of purged instances, which have no TTL
// (see report.New). Purges queue their rows, and one
// worker of the daprd reads them at a steady pace, so that a bulk purge does
// not load the store; rows are rare. A row whose reports all predate the
// purge is deleted at once. One with a report saved near or after the purge,
// by the clock of the daprd that saved it, can hold the report of an
// instance created again under the same ID: it is read again once that
// clock skew has passed, and deleted then unless the instance exists again,
// whose own purge deletes it.
type rowPurges struct {
	reports *report.Store
	queue   chan rowPurge
	// exists reports whether a workflow instance has state.
	exists func(ctx context.Context, instanceID string) (bool, error)
}

// rowRecheckAfter is how long after its purge a row left as recent is read
// again: once the clock skew allowed has passed. An integration test shortens
// it with DAPR_WORKFLOW_TEST_REPORT_ROW_RECHECK (test only, not a supported
// setting); unit tests replace it.
var rowRecheckAfter = sync.OnceValue(func() time.Duration {
	return common.EnvDurationOr("DAPR_WORKFLOW_TEST_REPORT_ROW_RECHECK", rowClockSkew+time.Second)
})

// rowPurge is a purged instance's tasks whose report rows to delete.
type rowPurge struct {
	instanceID string
	taskIDs    []int32
	purgedAt   time.Time
	// recheck marks the rows that a pass left to read again, at due; checks
	// counts the passes that did.
	recheck bool
	due     time.Time
	checks  int
}

// rowRechecks bounds the passes that read again the rows of a purge.
const rowRechecks = 3

// rowPurgeQueue bounds the purges waiting for their rows to be deleted, and
// those waiting to read again the rows they left as recent. A purge beyond it
// leaves its rows, if any: unread unless an instance is created again under
// the same ID, whose dispatches skip the reports saved before them.
const rowPurgeQueue = 1024

// newRowPurges returns nil when there are no rows.
func newRowPurges(reports *report.Store, exists func(context.Context, string) (bool, error)) *rowPurges {
	if reports == nil {
		return nil
	}
	return &rowPurges{
		reports: reports,
		queue:   make(chan rowPurge, rowPurgeQueue),
		exists:  exists,
	}
}

// instanceExists returns whether a workflow instance of workflowActorType has
// state.
func instanceExists(a actors.Interface, workflowActorType string) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, instanceID string) (bool, error) {
		ctx, cancel := context.WithTimeout(ctx, orphanCheckTimeout)
		defer cancel()
		st, err := a.State(ctx)
		if err != nil {
			return false, err
		}
		res, err := st.Get(ctx, &actorsapi.GetStateRequest{
			ActorType: workflowActorType,
			ActorID:   instanceID,
			Key:       wfstate.MetadataKey,
		}, false)
		if err != nil {
			return false, err
		}
		return res != nil && len(res.Data) > 0, nil
	}
}

// add queues the rows of a purge, without blocking. A nil p has nothing to
// delete.
func (p *rowPurges) add(instanceID string, taskIDs []int32, purgedAt time.Time) {
	if p == nil || len(taskIDs) == 0 {
		return
	}
	select {
	case p.queue <- rowPurge{instanceID: instanceID, taskIDs: taskIDs, purgedAt: purgedAt}:
	default:
		log.Debugf("Too many purges waiting: leaving any report rows of workflow '%s'", instanceID)
	}
}

// purgeFunc returns add for the orchestrator, or nil when p is nil.
func (p *rowPurges) purgeFunc() func(string, []int32, time.Time) {
	if p == nil {
		return nil
	}
	return p.add
}

// run deletes the queued rows until ctx ends.
func (p *rowPurges) run(ctx context.Context) {
	pace := time.NewTicker(purgeRowPace)
	defer pace.Stop()
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	// later holds the rows left to read again, in the order they are due.
	var later []rowPurge
	for {
		var due <-chan time.Time
		if len(later) > 0 {
			timer.Reset(time.Until(later[0].due))
			due = timer.C
		}
		var job rowPurge
		select {
		case <-ctx.Done():
			return
		case job = <-p.queue:
		case <-due:
			job, later = later[0], later[1:]
		}
		timer.Stop()
		var left []int32
		for _, id := range job.taskIDs {
			select {
			case <-ctx.Done():
				return
			case <-pace.C:
			}
			if p.purge(ctx, common.ActivityActorID(job.instanceID, id), job) {
				left = append(left, id)
			}
		}
		if len(left) == 0 {
			continue
		}
		if job.checks >= rowRechecks || len(later) >= rowPurgeQueue {
			log.Debugf("Leaving report rows of purged workflow '%s' that could not be read again", job.instanceID)
			continue
		}
		next := rowPurge{instanceID: job.instanceID, taskIDs: left, purgedAt: job.purgedAt, recheck: true, checks: job.checks + 1}
		next.due = time.Now().Add(rowRecheckAfter())
		if !job.recheck {
			next.due = job.purgedAt.Add(rowRecheckAfter())
		}
		i, _ := slices.BinarySearchFunc(later, next, func(a, b rowPurge) int { return a.due.Compare(b.due) })
		later = slices.Insert(later, i, next)
	}
}

// purge deletes the report row of key for job, and reports whether to read
// it again later: a row left as recent, one whose read or instance check
// failed, or one it deleted.
func (p *rowPurges) purge(ctx context.Context, key string, job rowPurge) bool {
	row, etag, err := p.reports.Load(ctx, key)
	if err != nil {
		return true
	}
	if row == nil {
		return false
	}
	if !job.recheck {
		// A recent report or refusal can be an instance's created again
		// since the purge, which the recheck finds.
		recent := job.purgedAt.Add(-rowClockSkew)
		if slices.ContainsFunc(row.Reports, func(r report.Report) bool { return r.SavedAt().After(recent) }) ||
			slices.ContainsFunc(row.Refusals, func(r report.Refusal) bool { return r.At.After(recent) }) {
			return true
		}
	} else {
		exists, err := p.exists(ctx, job.instanceID)
		if err != nil {
			return true
		}
		if exists {
			return false
		}
	}
	// Conditional on the row read: a report saved since is kept.
	if err := p.reports.Delete(ctx, key, etag); err != nil {
		log.Debugf("Failed to delete the report row of activity '%s' of a purged workflow: %v", key, err)
		return false
	}
	// A rewrite that read the row before the delete can write it again: on
	// Redis, an ETag passes on a key that no longer exists. The row is read
	// once more.
	return true
}

// pacer spaces the calls of its users, together, by an interval.
type pacer struct {
	lock sync.Mutex
	next time.Time
}

// wait returns once the caller's turn has come, false if ctx ended first.
func (p *pacer) wait(ctx context.Context, every time.Duration) bool {
	p.lock.Lock()
	now := time.Now()
	at := now
	if p.next.After(now) {
		at = p.next
	}
	p.next = at.Add(every)
	p.lock.Unlock()
	if !at.After(now) {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(at.Sub(now))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
