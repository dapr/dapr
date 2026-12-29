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

package connector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/dapr/dapr/pkg/actors"
	"github.com/dapr/dapr/pkg/config"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/runtime/channels"
	"github.com/dapr/dapr/pkg/runtime/scheduler/internal/cluster"
	"github.com/dapr/dapr/pkg/runtime/scheduler/internal/loops"
	"github.com/dapr/dapr/pkg/runtime/wfengine"
	"github.com/dapr/kit/events/loop"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.scheduler.loops.connector")

type Options struct {
	Namespace    string
	AppID        string
	ActorAddress string
	WorkflowSpec *config.WorkflowSpec

	Actors   actors.Interface
	Channels *channels.Channels
	WFEngine wfengine.Interface

	PlacementAddresses []string
}

// host is the connections to one scheduler host and the cluster that runs the
// streams on them.
type host struct {
	clients    []schedulerv1pb.SchedulerClient
	closeConns []context.CancelFunc

	// cancel stops the cluster and done is closed once it has stopped. Both
	// are nil while no cluster runs.
	cancel context.CancelFunc
	done   chan struct{}
}

type connector struct {
	namespace          string
	appID              string
	workflowSpec       *config.WorkflowSpec
	actors             actors.Interface
	channels           *channels.Channels
	wfEngine           wfengine.Interface
	placementAddresses []string

	currentAppRunning   bool
	currentActorTypes   []string
	currentActorAddress string
	// hosts is keyed by scheduler address. Each host has its own cluster so
	// that a host which stays in the host list keeps its streams, and the
	// jobs in flight on them, when another host joins or leaves.
	hosts             map[string]*host
	supportsPullSlots bool

	// pull is the sidecar's pull dispatch state. It outlives the clusters so
	// pull activities keep running across scheduler stream reconnects.
	pull *cluster.Pull
}

func New(opts Options) loop.Interface[loops.EventConn] {
	return loop.New[loops.EventConn](1024).NewLoop(&connector{
		namespace:           opts.Namespace,
		appID:               opts.AppID,
		workflowSpec:        opts.WorkflowSpec,
		actors:              opts.Actors,
		channels:            opts.Channels,
		wfEngine:            opts.WFEngine,
		currentActorAddress: opts.ActorAddress,
		placementAddresses:  opts.PlacementAddresses,
	})
}

func (c *connector) Handle(ctx context.Context, event loops.EventConn) error {
	switch e := event.(type) {
	case *loops.Reconnect:
		c.handleReconnect(ctx, e)
	case *loops.Connect:
		c.handleConnect(ctx, e)
	case *loops.Disconnect:
		c.handleDisconnect()
	case *loops.Close:
		c.handleDisconnect()
	default:
		return fmt.Errorf("unexpected event type %T", event)
	}

	return nil
}

func (c *connector) handleConnect(ctx context.Context, e *loops.Connect) {
	next := make(map[string]*host, len(e.Clients))
	for i, closeConn := range e.CloseConns {
		// A connection without an address cannot be matched to a host that
		// stays, so it is always replaced.
		var addr string
		if i < len(e.Addresses) {
			addr = e.Addresses[i]
		}
		h, ok := next[addr]
		if !ok {
			h = new(host)
			next[addr] = h
		}
		h.closeConns = append(h.closeConns, closeConn)
		if i < len(e.Clients) {
			h.clients = append(h.clients, e.Clients[i])
		}
	}

	// The streams of a host that stays are kept: closing them cancels the
	// jobs they are delivering, and a canceled workflow turn runs again and
	// can schedule its activities a second time. Pull support is part of
	// every stream, so a change of it replaces them all.
	keep := e.SupportsPullSlots == c.supportsPullSlots
	var gone []*host
	for addr, old := range c.hosts {
		if dialed, ok := next[addr]; ok && keep && addr != "" && len(dialed.clients) == len(old.clients) {
			closeHosts(dialed)
			next[addr] = old
			continue
		}
		gone = append(gone, old)
	}
	closeHosts(gone...)

	c.hosts = next
	c.supportsPullSlots = e.SupportsPullSlots
	if c.pull == nil {
		c.pull = cluster.NewPull(ctx)
	}
	// With pull off no stream will take a held result.
	if e.SupportsPullSlots {
		c.pull.Retain(e.Addresses)
	} else {
		c.pull.Retain(nil)
	}
	c.maybeClientConnect(ctx)
}

func (c *connector) handleDisconnect() {
	closeHosts(slices.Collect(maps.Values(c.hosts))...)
	c.hosts = nil
}

func (c *connector) handleReconnect(ctx context.Context, e *loops.Reconnect) {
	closeClusters(slices.Collect(maps.Values(c.hosts))...)

	if e.AppTarget != nil {
		c.currentAppRunning = *e.AppTarget
	}

	if e.ActorTypes != nil {
		c.currentActorTypes = *e.ActorTypes
	}

	c.maybeClientConnect(ctx)
}

// closeHosts stops the clusters of the hosts, then closes their connections.
func closeHosts(hosts ...*host) {
	closeClusters(hosts...)
	for _, h := range hosts {
		for _, closeCon := range h.closeConns {
			closeCon()
		}
		h.closeConns = nil
	}
}

// closeClusters stops the clusters of the hosts and waits for them. All are
// canceled before any is waited for, as when they were a single cluster.
func closeClusters(hosts ...*host) {
	for _, h := range hosts {
		if h.cancel != nil {
			h.cancel()
		}
	}
	for _, h := range hosts {
		if h.done != nil {
			<-h.done
		}
		h.cancel, h.done = nil, nil
	}
}

// maybeClientConnect starts the cluster of every host that has none running.
func (c *connector) maybeClientConnect(ctx context.Context) {
	if !c.currentAppRunning && len(c.currentActorTypes) == 0 {
		return
	}

	var started bool
	for addr, h := range c.hosts {
		if len(h.clients) == 0 || h.cancel != nil {
			continue
		}
		c.connect(ctx, addr, h)
		started = true
	}

	// Logged here and not by each host's cluster, so that it names every
	// scheduler once.
	if started && !c.supportsPullSlots && c.workflowSpec.HasPullActivityDispatch() {
		addrs := slices.Sorted(maps.Keys(c.hosts))
		addrs = slices.DeleteFunc(addrs, func(addr string) bool { return addr == "" })
		log.Warnf("Pull activity dispatch is configured but not every scheduler in %v supports it: activities use regular dispatch until they all do", addrs)
	}
}

func (c *connector) connect(ctx context.Context, addr string, h *host) {
	addresses := make([]string, len(h.clients))
	for i := range addresses {
		addresses[i] = addr
	}

	cluster := cluster.New(cluster.Options{
		Namespace:          c.namespace,
		AppID:              c.appID,
		WorkflowSpec:       c.workflowSpec,
		Actors:             c.actors,
		Channels:           c.channels,
		WFEngine:           c.wfEngine,
		PlacementAddresses: c.placementAddresses,

		AppTarget:    c.currentAppRunning,
		ActorTypes:   c.currentActorTypes,
		ActorAddress: c.currentActorAddress,
		Clients:      h.clients,

		Addresses:         addresses,
		SupportsPullSlots: c.supportsPullSlots,
		Pull:              c.pull,
	})

	ctx, h.cancel = context.WithCancel(ctx)
	doneCh := make(chan struct{})
	h.done = doneCh

	go func() {
		err := cluster.Run(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Error(err, "failed to run scheduler cluster clients")
		}

		close(doneCh)
	}()
}
