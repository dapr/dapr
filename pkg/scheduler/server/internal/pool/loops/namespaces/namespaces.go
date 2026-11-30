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

package namespaces

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/diagridio/go-etcd-cron/api"

	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops/connections"
	"github.com/dapr/kit/events/loop"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.scheduler.server.pool.loops.namespaces")

type Options struct {
	Cron             api.Interface
	CancelPool       context.CancelCauseFunc
	PlacementEnabled bool
	PlacementServed  func() bool
}

type connectionLoop struct {
	connections uint64
	loop        loop.Interface[loops.EventConn]
}

// namespaces is the main control loop for managing stream
// connections for each namespace.
type namespaces struct {
	cron             api.Interface
	cancelPool       context.CancelCauseFunc
	placementEnabled bool
	placementServed  func() bool

	// connections holds the active namespace connections.
	connections map[string]*connectionLoop
	loop        loop.Interface[loops.EventNS]

	// schedulerCount and schedulerIdx are the latest view of cluster
	// membership pushed by the leadership loop via SchedulerInfoUpdate.
	// Accessed only from the namespaces loop goroutine. Defaults to
	// {count: 1, idx: 0} so the first connection has sane gate shares
	// before the first leadership event arrives.
	schedulerCount int32
	schedulerIdx   int32

	wg sync.WaitGroup
}

func New(opts Options) loop.Interface[loops.EventNS] {
	ns := &namespaces{
		cron:             opts.Cron,
		cancelPool:       opts.CancelPool,
		placementEnabled: opts.PlacementEnabled,
		placementServed:  opts.PlacementServed,
		connections:      make(map[string]*connectionLoop),
		schedulerCount:   1,
		schedulerIdx:     0,
	}

	ns.loop = loop.New[loops.EventNS](1024).NewLoop(ns)
	return ns.loop
}

func (n *namespaces) Handle(ctx context.Context, event loops.EventNS) error {
	switch e := event.(type) {
	case *loops.ConnAdd:
		return n.handleAdd(ctx, e)
	case *loops.ConnCloseStream:
		return n.handleCloseStream(e)
	case *loops.ConnCloseNamespace:
		return n.handleCloseNamespace(e)
	case *loops.TriggerRequest:
		return n.handleTriggerRequest(e)
	case *loops.SchedulerInfoUpdate:
		return n.handleSchedulerInfoUpdate(e)
	case *loops.PullSlotsUpdate:
		n.forward(e.Namespace, e)
		return nil
	case *loops.PullResult:
		n.forward(e.Namespace, e)
		return nil
	case *loops.Shutdown:
		return n.handleShutdown(e)
	default:
		return fmt.Errorf("unknown namespaces event type: %T", e)
	}
}

// handleAdd adds a connection to the pool for a given namespace/appID.
func (n *namespaces) handleAdd(ctx context.Context, add *loops.ConnAdd) error {
	connLoop, ok := n.connections[add.Request.GetNamespace()]
	if !ok {
		loop := connections.New(connections.Options{
			Cron:             n.cron,
			NamespaceLoop:    n.loop,
			PlacementEnabled: n.placementEnabled,
			PlacementServed:  n.placementServed,
		})

		n.wg.Go(func() {
			err := loop.Run(ctx)
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Errorf("Error running namespaces loop: %v", err)
				n.cancelPool(err)
			}
		})

		connLoop = &connectionLoop{
			loop:        loop,
			connections: 0,
		}

		n.connections[add.Request.GetNamespace()] = connLoop

		// Seed the new connections loop with the current scheduler view so
		// its concurrency gates start with correct local shares without
		// waiting for the next leadership event.
		loop.Enqueue(&loops.SchedulerInfoUpdate{
			Count: n.schedulerCount,
			Idx:   n.schedulerIdx,
		})
	}

	connLoop.connections++
	connLoop.loop.Enqueue(add)

	return nil
}

// handleSchedulerInfoUpdate caches the latest cluster view and fans it out to
// every existing connection loop.
func (n *namespaces) handleSchedulerInfoUpdate(e *loops.SchedulerInfoUpdate) error {
	n.schedulerCount = e.Count
	n.schedulerIdx = e.Idx
	for _, connLoop := range n.connections {
		connLoop.loop.Enqueue(e)
	}
	return nil
}

// handleCloseStream handles a close stream request.
func (n *namespaces) handleCloseStream(closeStream *loops.ConnCloseStream) error {
	connLoop, ok := n.connections[closeStream.Namespace]
	if !ok {
		return nil
	}

	// Guard against a stray duplicate close event: an unguarded decrement can
	// wrap the counter. Namespace deletion is NOT decided here: the
	// connections loop owns the authoritative stream set and confirms
	// emptiness with a ConnCloseNamespace event, so a stray or duplicate
	// close cannot delete a namespace that still has live streams.
	if connLoop.connections > 0 {
		connLoop.connections--
	}
	connLoop.loop.Enqueue(closeStream)

	return nil
}

// handleCloseNamespace deletes a namespace once its connections loop has
// confirmed its last stream is gone AND no add has arrived since (the
// connection count covers the window between the confirmation being enqueued
// and processed).
func (n *namespaces) handleCloseNamespace(closeNS *loops.ConnCloseNamespace) error {
	connLoop, ok := n.connections[closeNS.Namespace]
	if !ok || connLoop.connections != 0 {
		return nil
	}

	delete(n.connections, closeNS.Namespace)
	connLoop.loop.Close(new(loops.Shutdown))

	return nil
}

// handleTriggerRequest handles a trigger request for a job.
func (n *namespaces) handleTriggerRequest(req *loops.TriggerRequest) error {
	loop, ok := n.connections[req.Job.GetMetadata().GetNamespace()]
	if !ok {
		req.ResultFn(api.TriggerResponseResult_UNDELIVERABLE)
		return nil
	}

	loop.loop.Enqueue(req)
	return nil
}

// forward hands a stream's event to its namespace's connections loop.
func (n *namespaces) forward(namespace string, e loops.EventConn) {
	if connLoop, ok := n.connections[namespace]; ok {
		connLoop.loop.Enqueue(e)
	}
}

// handleShutdown handles the shutdown of the connections.
func (n *namespaces) handleShutdown(shutdown *loops.Shutdown) error {
	defer n.wg.Wait()

	for _, conn := range n.connections {
		conn.loop.Close(shutdown)
	}

	clear(n.connections)

	return nil
}
