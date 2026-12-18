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

package hosts

import (
	"context"
	"fmt"
	"slices"

	"github.com/dapr/kit/logger"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/runtime/scheduler/internal/loops"
	"github.com/dapr/dapr/pkg/scheduler/client"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/kit/events/loop"
)

var log = logger.NewLogger("dapr.runtime.scheduler.loops.hosts")

type Options struct {
	Security  security.Handler
	Connector loop.Interface[loops.EventConn]
	StreamN   uint
}

type hosts struct {
	// lastAddresses is the address set of the last reload actually applied.
	// WatchHosts re-emits the (unchanged) address list every time its own
	// stream reconnects, and rebuilding the clients for an identical set
	// tears down every WatchJobs stream for nothing: each teardown aborts
	// the streams' inflight triggers, which the scheduler then redelivers.
	// A single-instance flap at startup is enough to double-deliver a
	// due-now job.
	lastAddresses    []string
	lastSupportsPull bool

	security  security.Handler
	streamN   uint
	connector loop.Interface[loops.EventConn]
}

func New(opts Options) loop.Interface[loops.EventHost] {
	return loop.New[loops.EventHost](1024).NewLoop(&hosts{
		streamN:   opts.StreamN,
		security:  opts.Security,
		connector: opts.Connector,
	})
}

func (h *hosts) Handle(ctx context.Context, event loops.EventHost) error {
	switch e := event.(type) {
	case *loops.ReloadClients:
		return h.handleReloadClients(ctx, e)
	case *loops.Close:
		return nil
	default:
		return fmt.Errorf("unexpected event type %T", e)
	}
}

func (h *hosts) handleReloadClients(ctx context.Context, event *loops.ReloadClients) error {
	addrs := slices.Clone(event.Addresses)
	slices.Sort(addrs)
	if slices.Equal(addrs, h.lastAddresses) && event.SupportsPullGrants == h.lastSupportsPull {
		log.Debugf("Scheduler host addresses unchanged, keeping existing connections: %v", event.Addresses)
		return nil
	}

	var (
		clients    []schedulerv1pb.SchedulerClient
		closeConns []context.CancelFunc
		addresses  []string
	)

	for range h.streamN {
		for _, addr := range event.Addresses {
			client, closeCon, err := client.New(ctx, addr, h.security)
			if err != nil {
				for _, cc := range closeConns {
					cc()
				}
				return fmt.Errorf("failed to create scheduler client for address %s: %w", addr, err)
			}

			clients = append(clients, client)
			closeConns = append(closeConns, closeCon)
			addresses = append(addresses, addr)
		}
	}

	h.connector.Enqueue(&loops.Connect{
		Clients:            clients,
		CloseConns:         closeConns,
		Addresses:          addresses,
		SupportsPullGrants: event.SupportsPullGrants,
	})
	h.lastAddresses = addrs
	h.lastSupportsPull = event.SupportsPullGrants

	return nil
}
