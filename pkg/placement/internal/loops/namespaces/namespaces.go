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

package namespaces

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/dapr/pkg/placement/internal/authorizer"
	"github.com/dapr/dapr/pkg/placement/internal/loops"
	"github.com/dapr/dapr/pkg/placement/internal/loops/disseminator"
	"github.com/dapr/kit/events/loop"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.placement.server.loops.namespaces")

type Options struct {
	CancelPool                  context.CancelCauseFunc
	ReplicationFactor           int64
	Authorizer                  *authorizer.Authorizer
	DisseminationTimeout        time.Duration
	DisseminationCoalesceWindow time.Duration
}

type disseminatorLoop struct {
	connections uint64
	loop        loop.Interface[loops.EventDisseminator]

	// closing tells the disseminator to drop what is queued ahead of the
	// Shutdown its loop is closed with.
	closing *atomic.Bool
}

// namespaces is the main control loop for managing stream
// connections for each namespace.
type namespaces struct {
	cancelPool                  context.CancelCauseFunc
	replicationFactor           int64
	disseminationTimeout        time.Duration
	disseminationCoalesceWindow time.Duration

	// disseminators holds the active namespace connections.
	disseminators map[string]*disseminatorLoop
	loop          loop.Interface[loops.EventNamespace]
	authorizer    *authorizer.Authorizer

	// closing holds, per namespace (string to chan struct{}), a channel which is closed once the
	// disseminator previously serving that namespace has finished shutting
	// down. A new disseminator for the same namespace does not start before
	// the previous one has gone.
	closing sync.Map

	wg sync.WaitGroup
}

func New(opts Options) loop.Interface[loops.EventNamespace] {
	ns := &namespaces{
		cancelPool:                  opts.CancelPool,
		replicationFactor:           opts.ReplicationFactor,
		disseminators:               make(map[string]*disseminatorLoop),
		authorizer:                  opts.Authorizer,
		disseminationTimeout:        opts.DisseminationTimeout,
		disseminationCoalesceWindow: opts.DisseminationCoalesceWindow,
	}

	ns.loop = loop.New[loops.EventNamespace](1024).NewLoop(ns)
	return ns.loop
}

func (n *namespaces) Handle(ctx context.Context, event loops.EventNamespace) error {
	switch e := event.(type) {
	case *loops.ConnAdd:
		return n.handleAdd(ctx, e)
	case *loops.ConnCloseStream:
		return n.handleCloseStream(e)
	case *loops.ReportedHost:
		return n.handleReportedHost(e)
	case *loops.Shutdown:
		return n.handleShutdown(e)
	case *loops.StateTableRequest:
		n.handleStatePlacement(e)
	default:
		panic(fmt.Sprintf("unknown namespaces event type: %T", e))
	}

	return nil
}

func (n *namespaces) handleAdd(ctx context.Context, add *loops.ConnAdd) error {
	ns := add.InitialHost.GetNamespace()

	dissLoop, ok := n.disseminators[ns]
	if !ok {
		dissClosing := new(atomic.Bool)
		loop := disseminator.New(disseminator.Options{
			Closing:                     dissClosing,
			ReplicationFactor:           n.replicationFactor,
			NamespaceLoop:               n.loop,
			Authorizer:                  n.authorizer,
			DisseminationTimeout:        n.disseminationTimeout,
			DisseminationCoalesceWindow: n.disseminationCoalesceWindow,
			Namespace:                   ns,
		})

		// The previous disseminator of this namespace may still be shutting
		// down in the background. Do not run alongside it, so that its
		// teardown (metrics reset, stream closes) cannot interleave with ours.
		var closing chan struct{}
		if v, loaded := n.closing.LoadAndDelete(ns); loaded {
			closing, _ = v.(chan struct{})
		}

		n.wg.Go(func() {
			if closing != nil {
				<-closing
			}

			err := loop.Run(ctx)
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Errorf("Error running namespaces loop: %v", err)
				n.cancelPool(err)
			}
		})

		dissLoop = &disseminatorLoop{
			loop:        loop,
			connections: 0,
			closing:     dissClosing,
		}

		n.disseminators[add.InitialHost.GetNamespace()] = dissLoop
	}

	dissLoop.connections++
	dissLoop.loop.Enqueue(add)

	return nil
}

// handleCloseStream handles a close stream request.
func (n *namespaces) handleCloseStream(closeStream *loops.ConnCloseStream) error {
	dissLoop, ok := n.disseminators[closeStream.Namespace]
	if !ok {
		return nil
	}

	dissLoop.connections--
	dissLoop.loop.Enqueue(closeStream)

	if dissLoop.connections == 0 {
		delete(n.disseminators, closeStream.Namespace)

		// Close only returns once the disseminator has been through every
		// event still in its queue, whose length is up to the clients of that
		// namespace. Tear it down in the background rather than blocking this
		// loop, which serves every namespace.
		dissLoop.closing.Store(true)
		closing := make(chan struct{})
		n.closing.Store(closeStream.Namespace, closing)
		n.wg.Go(func() {
			// Remove the entry once done, so that a namespace which never
			// comes back does not leave one behind.
			defer func() {
				close(closing)
				n.closing.CompareAndDelete(closeStream.Namespace, closing)
			}()
			dissLoop.loop.Close(&loops.Shutdown{
				Error: closeStream.Error,
			})
			disseminator.LoopFactory.CacheLoop(dissLoop.loop)
		})
	}

	return nil
}

// handleReportedHost handles a reported host event.
func (n *namespaces) handleReportedHost(report *loops.ReportedHost) error {
	loop, ok := n.disseminators[report.Host.GetNamespace()]
	if !ok {
		// Ignore reported hosts for namespaces without active connections.
		return nil
	}

	loop.loop.Enqueue(report)
	return nil
}

// handleShutdown handles the shutdown of the connections.
func (n *namespaces) handleShutdown(shutdown *loops.Shutdown) error {
	defer n.wg.Wait()

	for _, conn := range n.disseminators {
		conn.closing.Store(true)
		conn.loop.Close(shutdown)
	}

	clear(n.disseminators)

	return nil
}
