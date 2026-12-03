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

package connections

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/diagridio/go-etcd-cron/api"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/monitoring"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops/connections/pull"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops/connections/store"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops/stream"
	"github.com/dapr/kit/events/loop"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.scheduler.server.pool.loops.connections")

var (
	loopFactory = loop.New[loops.EventConn](1024)
	connsCache  = sync.Pool{New: func() any {
		return &connections{
			streams:          make(map[uint64]context.CancelFunc),
			streamLoops:      make(map[uint64]loop.Interface[loops.EventStream]),
			streamPool:       store.New(),
			concurrencyGates: make(map[string]*concurrencyGate),
			streamGateKeys:   make(map[uint64][]string),
		}
	}}
)

type Options struct {
	Cron          api.Interface
	NamespaceLoop loop.Interface[loops.EventNS]

	// PlacementEnabled reports whether this scheduler serves placement.
	PlacementEnabled bool
	// PlacementServed reports whether sidecars take placement from the
	// schedulers right now. Nil means never.
	PlacementServed func() bool
}

// connections is a control loop that creates and manages stream connections,
// piping trigger requests.
type connections struct {
	cron             api.Interface
	nsLoop           loop.Interface[loops.EventNS]
	loop             loop.Interface[loops.EventConn]
	placementEnabled bool
	placementServed  func() bool

	// schedulerCount and schedulerIdx are the latest view of cluster
	// membership, updated by SchedulerInfoUpdate events. Only accessed from
	// the connections loop goroutine, so plain fields are race-free.
	// Defaults to {count: 1, idx: 0} until the first event arrives.
	schedulerCount uint32
	schedulerIdx   uint32

	streams          map[uint64]context.CancelFunc
	streamLoops      map[uint64]loop.Interface[loops.EventStream]
	streamIDx        uint64
	streamPool       *store.Store
	concurrencyGates map[string]*concurrencyGate
	streamGateKeys   map[uint64][]string
	pull             *pull.Dispatcher
	namespace        string

	// gatesRetained: a gate is kept only for pull triggers that outlived
	// their stream, and goes once they release it.
	gatesRetained bool

	wg sync.WaitGroup
}

func New(opts Options) loop.Interface[loops.EventConn] {
	conns := connsCache.Get().(*connections)

	conns.cron = opts.Cron
	conns.nsLoop = opts.NamespaceLoop
	conns.placementEnabled = opts.PlacementEnabled
	conns.placementServed = opts.PlacementServed
	conns.streamIDx = 0
	conns.schedulerCount = 1
	conns.schedulerIdx = 0
	conns.gatesRetained = false

	conns.loop = loopFactory.NewLoop(conns)
	conns.pull = conns.newPull()
	return conns.loop
}

// newPull returns the pull dispatch state for this loop, wired to its streams
// and concurrency gates.
func (c *connections) newPull() *pull.Dispatcher {
	return pull.New(pull.Options{
		Loop: c.loop,
		StreamLoop: func(streamIDx uint64) (loop.Interface[loops.EventStream], bool) {
			streamLoop, ok := c.streamLoops[streamIDx]
			return streamLoop, ok
		},
		AcquireGates: c.acquireTriggerGates,
		ReleaseGates: func(keys []string) {
			// A pull trigger without gates frees nothing on its way out:
			// only a slot report does.
			if len(keys) == 0 {
				return
			}
			c.handleConcurrencyRelease(&loops.ConcurrencyRelease{GateKeys: keys})
		},
		Requeue:   c.handleTriggerRequest,
		Owner:     c.actorOwner,
		Idle:      c.maybeCloseNamespace,
		MaxParked: maxPendingPerGate,
	})
}

func (c *connections) Handle(ctx context.Context, event loops.EventConn) error {
	switch e := event.(type) {
	case *loops.ConnAdd:
		return c.handleAdd(ctx, e)
	case *loops.ConnCloseStream:
		c.handleCloseStream(e)
	case *loops.TriggerRequest:
		c.handleTriggerRequest(e)
	case *loops.ConcurrencyRelease:
		c.handleConcurrencyRelease(e)
	case *loops.SchedulerInfoUpdate:
		c.handleSchedulerInfoUpdate(e)
	case *loops.PullSlotsUpdate:
		c.pull.HandleSlots(e)
	case *loops.PullResult:
		c.pull.HandleResult(e)
	case *loops.ConnRun:
		e.Fn()
	case *loops.Shutdown:
		c.handleShutdown()
	default:
		return fmt.Errorf("unknown connections event type: %T", e)
	}

	return nil
}

// handleSchedulerInfoUpdate applies a new cluster view and drains pending
// queues so newly-available capacity (on an idx rebalance or a shrink) is
// used without waiting for the next release.
func (c *connections) handleSchedulerInfoUpdate(e *loops.SchedulerInfoUpdate) {
	//nolint:gosec // count is guarded to be non-negative by the caller
	count := max(uint32(e.Count), 1)
	//nolint:gosec // idx is non-negative
	idx := uint32(e.Idx)

	// The leadership loop republishes the view on every event it handles,
	// including sidecars of any namespace connecting and disconnecting. An
	// unchanged view frees no capacity, so there is nothing to drain: a full
	// gate's drain walks its whole pending queue without dispatching.
	if count == c.schedulerCount && idx == c.schedulerIdx {
		return
	}

	c.schedulerCount = count
	c.schedulerIdx = idx
	c.pull.SetRotation(int(c.schedulerIdx))

	for key, gate := range c.concurrencyGates {
		if gate.pendingLen() > 0 {
			c.drainPending(key, gate)
		}
	}
	c.pull.Drain()
}

// handleAdd adds a connection to the pool for a given namespace/appID.
func (c *connections) handleAdd(ctx context.Context, add *loops.ConnAdd) error {
	c.namespace = add.Request.GetNamespace()
	streamIDx := c.streamIDx
	c.streamIDx++

	streamLoop, err := stream.New(ctx, stream.Options{
		IDx:           streamIDx,
		Add:           add,
		Cron:          c.cron,
		NamespaceLoop: c.nsLoop,
	})
	if err != nil {
		// A stream that fails to register must never take down this loop:
		// that tears down every stream in the namespace and, through the
		// namespaces loop, the whole pool. Cancel just this stream so its
		// WatchJobs handler returns, and close it through the namespaces loop
		// like any other stream so the connection it already counted for this
		// add is released (and the namespace deleted if it was the last). The
		// placeholder lets the forwarded close take the known-stream path.
		log.Errorf("Failed to add stream connection %s/%s: %v", add.Request.GetNamespace(), add.Request.GetAppId(), err)
		add.Cancel(err)
		c.streams[streamIDx] = func() {}
		c.nsLoop.Enqueue(&loops.ConnCloseStream{
			StreamIDx: streamIDx,
			Namespace: add.Request.GetNamespace(),
		})
		return nil
	}

	c.wg.Go(func() {
		_ = streamLoop.Run(ctx)
	})

	var appID *string
	ts := add.Request.GetAcceptJobTypes()
	if len(ts) == 0 || slices.Contains(add.Request.GetAcceptJobTypes(), schedulerv1pb.JobTargetType_JOB_TARGET_TYPE_JOB) {
		appID = new(add.Request.GetAppId())
	}

	c.streams[streamIDx] = c.streamPool.Add(store.Options{
		Loop:         streamLoop,
		AppID:        appID,
		ActorTypes:   add.Request.GetActorTypes(),
		ActorAddress: add.Request.ActorAddress,
	})
	c.streamLoops[streamIDx] = streamLoop

	c.updateConcurrencyLimits(streamIDx, add.Request)
	c.pull.AddStream(streamIDx, add.Request)
	c.pull.Drain()

	return nil
}

func (c *connections) updateConcurrencyLimits(streamIDx uint64, req *schedulerv1pb.WatchJobsRequestInitial) {
	var keys []string
	for _, limit := range req.GetConcurrencyLimits() {
		if limit.GetMaxConcurrent() <= 0 {
			continue
		}
		actor := limit.GetActor()
		if actor == nil {
			continue
		}
		key := actor.GetType()
		if limit.Name != nil {
			key += ":" + limit.GetName()
		}
		keys = append(keys, key)
		//nolint:gosec // guarded by <= 0 check above
		if gate, ok := c.concurrencyGates[key]; ok {
			gate.globalLimit = uint32(limit.GetMaxConcurrent())
		} else {
			c.concurrencyGates[key] = &concurrencyGate{globalLimit: uint32(limit.GetMaxConcurrent())}
		}
	}
	c.streamGateKeys[streamIDx] = keys

	c.removeOrphanedGates()
}

// removeOrphanedGates deletes gates that no active stream references.
func (c *connections) removeOrphanedGates() {
	referenced := make(map[string]struct{})
	for _, keys := range c.streamGateKeys {
		for _, key := range keys {
			referenced[key] = struct{}{}
		}
	}
	c.gatesRetained = c.pull.MarkGates(referenced)

	for key, gate := range c.concurrencyGates {
		if _, ok := referenced[key]; !ok {
			for req := gate.dequeue(); req != nil; req = gate.dequeue() {
				req.ResultFn(api.TriggerResponseResult_UNDELIVERABLE)
			}
			delete(c.concurrencyGates, key)
		}
	}
}

// acquireGates attempts to acquire all gates for the given keys. It returns
// the keys successfully acquired and whether all were acquired. On partial
// success (acquired != nil && !ok) the caller must release the acquired gates.
func (c *connections) acquireGates(gateKeys []string) (acquired []string, ok bool) {
	for _, key := range gateKeys {
		gate := c.concurrencyGates[key]
		if !gate.tryAcquire(c.schedulerCount, c.schedulerIdx) {
			return acquired, false
		}
		acquired = append(acquired, key)
	}
	return acquired, true
}

// acquireTriggerGates acquires all of req's shared concurrency gates or none,
// returning the keys held, or the key of the gate that was full.
func (c *connections) acquireTriggerGates(req *loops.TriggerRequest) ([]string, string, bool) {
	keys := c.gateKeysForTrigger(req)
	acquired, ok := c.acquireGates(keys)
	if !ok {
		c.releaseGates(acquired)
		return nil, keys[len(acquired)], false
	}
	for _, key := range keys {
		monitoring.RecordConcurrencyInflight(key, int64(c.concurrencyGates[key].current))
	}
	return keys, "", true
}

func (c *connections) releaseGates(keys []string) {
	for _, key := range keys {
		if gate, ok := c.concurrencyGates[key]; ok {
			gate.release()
		}
	}
}

func (c *connections) handleTriggerRequest(req *loops.TriggerRequest) {
	if c.pull.HandleTrigger(req) {
		return
	}

	streamLoop, ok := c.getStreamLoop(req.Job.GetMetadata())
	if !ok {
		req.ResultFn(api.TriggerResponseResult_UNDELIVERABLE)
		return
	}

	gateKeys := c.gateKeysForTrigger(req)
	if len(gateKeys) == 0 {
		streamLoop.Enqueue(req)
		return
	}

	// Gates are released either by the ConcurrencyRelease event wired in
	// dispatchWithGates (happy path), or by the deferred releaseGates call
	// below on any early return. dispatched is set to true only when we hand
	// the request off to the stream loop.
	var acquired []string
	dispatched := false
	defer func() {
		if !dispatched {
			c.releaseGates(acquired)
		}
	}()

	var gotAll bool
	acquired, gotAll = c.acquireGates(gateKeys)
	if !gotAll {
		throttledKey := gateKeys[len(acquired)]
		monitoring.RecordConcurrencyThrottled(throttledKey)
		primaryGate := c.concurrencyGates[gateKeys[0]]
		if !primaryGate.enqueue(req) {
			req.ResultFn(api.TriggerResponseResult_FAILED)
		} else {
			monitoring.RecordConcurrencyPending(gateKeys[0], int64(primaryGate.pendingLen()))
		}
		return
	}

	c.dispatchWithGates(streamLoop, req, gateKeys)
	dispatched = true
}

func (c *connections) gateKeysForTrigger(req *loops.TriggerRequest) []string {
	meta := req.Job.GetMetadata()

	var typeKey string
	switch t := meta.GetTarget().GetType().(type) {
	case *schedulerv1pb.JobTargetMetadata_Actor:
		typeKey = t.Actor.GetType()
	default:
		return nil
	}

	var keys []string

	if _, ok := c.concurrencyGates[typeKey]; ok {
		keys = append(keys, typeKey)
	}

	if meta.ConcurrencyKey != nil {
		namedKey := typeKey + ":" + meta.GetConcurrencyKey()
		if _, ok := c.concurrencyGates[namedKey]; ok {
			keys = append(keys, namedKey)
		}
	}

	return keys
}

func (c *connections) dispatchWithGates(streamLoop loop.Interface[loops.EventStream], req *loops.TriggerRequest, gateKeys []string) {
	for _, key := range gateKeys {
		if gate, ok := c.concurrencyGates[key]; ok {
			monitoring.RecordConcurrencyInflight(key, int64(gate.current))
		}
	}
	originalResultFn := req.ResultFn
	req.ResultFn = func(result api.TriggerResponseResult) {
		originalResultFn(result)
		c.loop.Enqueue(&loops.ConcurrencyRelease{
			GateKeys: gateKeys,
		})
	}
	streamLoop.Enqueue(req)
}

// handleConcurrencyRelease releases every gate the trigger held before
// draining any of them. Pending triggers wait on their first gate, so
// draining that gate while a later gate of the same trigger is still held
// would fail to acquire it, and nothing would retry once it was released.
func (c *connections) handleConcurrencyRelease(rel *loops.ConcurrencyRelease) {
	for _, key := range rel.GateKeys {
		gate, ok := c.concurrencyGates[key]
		if !ok {
			continue
		}

		gate.release()
		monitoring.RecordConcurrencyInflight(key, int64(gate.current))
	}

	if c.gatesRetained {
		c.removeOrphanedGates()
	}

	for _, key := range rel.GateKeys {
		if gate, ok := c.concurrencyGates[key]; ok {
			c.drainPending(key, gate)
		}
	}

	// A pull trigger may be parked behind a type or per-name gate. Hashed
	// pending is drained first, so behind a shared gate, such as a global
	// activity limit over activities with mixed dispatch modes, pull work
	// waits until the hashed queue for that gate is empty.
	c.pull.DrainReleased()
}

// drainPending scans the pending queue to find a trigger that can acquire all
// required gates. This avoids head-of-line blocking when the first pending
// trigger is blocked on a different gate than the one that just released.
// Requests skipped by the scan are returned to the front of the queue in
// their original order, so an elder trigger is never rotated behind fresher
// arrivals.
func (c *connections) drainPending(key string, gate *concurrencyGate) {
	defer func() {
		monitoring.RecordConcurrencyPending(key, int64(gate.pendingLen()))
	}()

	n := gate.pendingLen()
	var skipped []*loops.TriggerRequest
	for range n {
		next := gate.dequeue()
		if next == nil {
			break
		}

		dispatched, consumed := c.tryDispatchPending(next)
		if !consumed {
			skipped = append(skipped, next)
		}
		if dispatched {
			break
		}
	}

	gate.requeueFront(skipped)
}

// tryDispatchPending attempts to dispatch a single pending trigger. Returns
// dispatched=true iff the trigger was handed to a stream loop, and
// consumed=true when the caller no longer owns the request (dispatched, or
// resolved undeliverable). On gate acquisition failure the request stays with
// the caller to requeue at its original position, and partially-acquired
// gates are released via defer.
func (c *connections) tryDispatchPending(next *loops.TriggerRequest) (dispatched, consumed bool) {
	streamLoop, ok := c.getStreamLoop(next.Job.GetMetadata())
	if !ok {
		next.ResultFn(api.TriggerResponseResult_UNDELIVERABLE)
		return false, true
	}

	gateKeys := c.gateKeysForTrigger(next)

	var acquired []string
	defer func() {
		if !dispatched {
			c.releaseGates(acquired)
		}
	}()

	var gotAll bool
	acquired, gotAll = c.acquireGates(gateKeys)
	if !gotAll {
		return false, false
	}

	c.dispatchWithGates(streamLoop, next, gateKeys)
	return true, true
}

// handleCloseStream handles a close stream request.
func (c *connections) handleCloseStream(closeStream *loops.ConnCloseStream) {
	cancel, ok := c.streams[closeStream.StreamIDx]
	if !ok {
		// Close events are deduplicated at the stream, so an unknown index is
		// unexpected, but it must never take down this loop: that tears down
		// every stream in the namespace. Log loudly and tolerate.
		log.Errorf("Ignoring close for unknown stream connection %d in namespace %s", closeStream.StreamIDx, closeStream.Namespace)
		return
	}

	delete(c.streams, closeStream.StreamIDx)
	delete(c.streamLoops, closeStream.StreamIDx)
	delete(c.streamGateKeys, closeStream.StreamIDx)
	cancel()

	c.pull.CloseStream(closeStream.StreamIDx)
	c.removeOrphanedGates()
	c.pull.Drain()

	c.maybeCloseNamespace()
}

// maybeCloseNamespace confirms to the namespaces loop that this loop has no
// stream left, so it can delete the namespace. This loop owns the
// authoritative stream set; deleting on the namespaces loop's own counting
// alone is unsafe against stray events. Unresolved pull triggers keep the
// loop until they resolve, so their sidecars can reattach.
func (c *connections) maybeCloseNamespace() {
	if len(c.streams) == 0 && !c.pull.HasFlights() {
		c.nsLoop.Enqueue(&loops.ConnCloseNamespace{
			Namespace: c.namespace,
		})
	}
}

// handleShutdown handles the shutdown of the connections.
func (c *connections) handleShutdown() {
	defer c.wg.Wait()

	for _, cancel := range c.streams {
		cancel()
	}

	clear(c.streams)
	clear(c.streamLoops)

	for _, gate := range c.concurrencyGates {
		for req := gate.dequeue(); req != nil; req = gate.dequeue() {
			req.ResultFn(api.TriggerResponseResult_UNDELIVERABLE)
		}
	}
	c.pull.Shutdown()
	clear(c.concurrencyGates)
	clear(c.streamGateKeys)

	// The loop object is deliberately NOT returned to the factory cache:
	// this handler runs inside the loop's own drain, before Close observes
	// completion, so a recycled loop could be reused and rewritten while the
	// closer still reads it (data race, and a lost close signal).
	connsCache.Put(c)
}

// actorOwner returns the actor address of the host that owns an actor. It is
// only known while sidecars take placement from the schedulers: otherwise
// they place actors by another hash.
func (c *connections) actorOwner(actorType, actorID string) (string, bool) {
	if !c.placementEnabled || c.placementServed == nil || !c.placementServed() {
		return "", false
	}
	return c.streamPool.ActorOwner(actorType, actorID)
}

// getStreamLoop returns a stream loop from the pool based on the metadata.
func (c *connections) getStreamLoop(meta *schedulerv1pb.JobMetadata) (loop.Interface[loops.EventStream], bool) {
	switch t := meta.GetTarget(); t.GetType().(type) {
	case *schedulerv1pb.JobTargetMetadata_Job:
		return c.streamPool.AppID(meta.GetAppId())
	case *schedulerv1pb.JobTargetMetadata_Actor:
		// Owner routing is only correct when this scheduler serves
		// placement; the placement service hashes differently.
		if !c.placementEnabled {
			return c.streamPool.ActorType(t.GetActor().GetType())
		}
		// Route the reminder to the placement owner host for this actor ID
		// when host addresses are known; round robin otherwise. A non-owner
		// host forwards to the owner via its own placement table, so a
		// stale or missing table costs one extra hop, never correctness.
		return c.streamPool.ActorHost(t.GetActor().GetType(), t.GetActor().GetId())
	default:
		return nil, false
	}
}
