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
	clients             []schedulerv1pb.SchedulerClient
	closeConns          []context.CancelFunc
	addresses           []string
	supportsPullGrants  bool

	// pull is the sidecar's pull dispatch state. It outlives the clusters so
	// pull activities keep running across scheduler stream reconnects.
	pull *cluster.Pull

	closeCluster context.CancelFunc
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
	c.handleDisconnect()

	c.clients = e.Clients
	c.closeConns = e.CloseConns
	c.addresses = e.Addresses
	c.supportsPullGrants = e.SupportsPullGrants
	if c.pull == nil {
		c.pull = cluster.NewPull(ctx)
	}
	// With pull off no stream will take a held result.
	if e.SupportsPullGrants {
		c.pull.Retain(e.Addresses)
	} else {
		c.pull.Retain(nil)
	}
	c.maybeClientConnect(ctx)
}

func (c *connector) handleDisconnect() {
	c.closeClusterConnections()
	c.closeClientConnections()
	c.clients = nil
}

func (c *connector) handleReconnect(ctx context.Context, e *loops.Reconnect) {
	c.closeClusterConnections()

	if e.AppTarget != nil {
		c.currentAppRunning = *e.AppTarget
	}

	if e.ActorTypes != nil {
		c.currentActorTypes = *e.ActorTypes
	}

	c.maybeClientConnect(ctx)
}

func (c *connector) closeClusterConnections() {
	if c.closeCluster == nil {
		return
	}

	c.closeCluster()
}

func (c *connector) closeClientConnections() {
	for _, closeCon := range c.closeConns {
		closeCon()
	}
	c.closeConns = nil
}

func (c *connector) maybeClientConnect(ctx context.Context) {
	if len(c.clients) == 0 || (!c.currentAppRunning && len(c.currentActorTypes) == 0) {
		return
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
		Clients:      c.clients,

		Addresses:          c.addresses,
		SupportsPullGrants: c.supportsPullGrants,
		Pull:               c.pull,
	})

	ctx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})

	go func() {
		err := cluster.Run(ctx)
		if err != nil && !errors.Is(err, context.Canceled) {
			log.Error(err, "failed to run scheduler cluster clients")
		}

		close(doneCh)
	}()

	c.closeCluster = func() {
		cancel()
		<-doneCh

		c.closeCluster = nil
	}
}
