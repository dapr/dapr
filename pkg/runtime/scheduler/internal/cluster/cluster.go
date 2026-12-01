/*
Copyright 2024 The Dapr Authors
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

package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/dapr/dapr/pkg/actors"
	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/config"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/runtime/channels"
	"github.com/dapr/dapr/pkg/runtime/wfengine"
	"github.com/dapr/kit/concurrency"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.scheduler.cluster")

type Options struct {
	Namespace          string
	AppID              string
	AppTarget          bool
	ActorTypes         []string
	ActorAddress       string
	WorkflowSpec       *config.WorkflowSpec
	PlacementAddresses []string

	Clients  []schedulerv1pb.SchedulerClient
	Actors   actors.Interface
	Channels *channels.Channels
	WFEngine wfengine.Interface

	// Addresses holds the scheduler address of each client.
	Addresses []string
	// SupportsPullSlots is true when every scheduler supports pull dispatch.
	SupportsPullSlots bool
	// Pull is the sidecar's pull dispatch state, kept across clusters.
	Pull *Pull
}

// Cluster manages connections to multiple schedulers.
type Cluster struct {
	namespace          string
	appID              string
	appTarget          bool
	actorTypes         []string
	actorAddress       string
	workflowSpec       *config.WorkflowSpec
	placementAddresses []string

	clients  []schedulerv1pb.SchedulerClient
	actors   actors.Interface
	channels *channels.Channels
	wfengine wfengine.Interface

	addresses         []string
	supportsPullSlots bool
	pull              *Pull
}

func New(opts Options) *Cluster {
	return &Cluster{
		namespace:          opts.Namespace,
		appID:              opts.AppID,
		appTarget:          opts.AppTarget,
		actorTypes:         opts.ActorTypes,
		actorAddress:       opts.ActorAddress,
		workflowSpec:       opts.WorkflowSpec,
		placementAddresses: opts.PlacementAddresses,
		clients:            opts.Clients,
		actors:             opts.Actors,
		channels:           opts.Channels,
		wfengine:           opts.WFEngine,
		addresses:          opts.Addresses,
		supportsPullSlots:  opts.SupportsPullSlots,
		pull:               opts.Pull,
	}
}

func (c *Cluster) Run(ctx context.Context) error {
	err := c.watchJobs(ctx)
	if err == nil {
		return nil
	}

	if err == io.EOF {
		log.Warnf("Received EOF, re-establishing connection: %v", err)
		return nil
	}

	if errors.Is(err, context.Canceled) {
		return nil
	}

	return fmt.Errorf("error watching scheduler jobs: %w", err)
}

// watchJobs watches for job triggers from all scheduler clients.
func (c *Cluster) watchJobs(ctx context.Context) error {
	req := &schedulerv1pb.WatchJobsRequest{
		WatchJobRequestType: &schedulerv1pb.WatchJobsRequest_Initial{
			Initial: &schedulerv1pb.WatchJobsRequestInitial{
				AppId:     c.appID,
				Namespace: c.namespace,
				// Lets schedulers gate the placement advertisement on every
				// connected sidecar being able to follow it.
				SupportsSchedulerPlacement: true,
				PlacementAddresses:         c.placementAddresses,
			},
		},
	}

	var acceptJobTypes []schedulerv1pb.JobTargetType
	if c.appTarget {
		acceptJobTypes = append(acceptJobTypes, schedulerv1pb.JobTargetType_JOB_TARGET_TYPE_JOB)
	}

	if len(c.actorTypes) > 0 {
		acceptJobTypes = append(acceptJobTypes, schedulerv1pb.JobTargetType_JOB_TARGET_TYPE_ACTOR_REMINDER)
		req.GetInitial().ActorTypes = c.actorTypes
		if c.actorAddress != "" {
			req.GetInitial().ActorAddress = &c.actorAddress
		}
	}

	req.GetInitial().AcceptJobTypes = acceptJobTypes
	req.GetInitial().ConcurrencyLimits = c.buildConcurrencyLimits()

	if len(c.clients) == 0 {
		log.Debug("No scheduler clients available, not watching jobs")
		<-ctx.Done()

		return ctx.Err()
	}

	runners := make([]concurrency.Runner, len(c.clients))
	connectors := make([]*connector, len(c.clients))

	pull, pullTypes := c.pull, c.pullTypes()
	if len(pullTypes) == 0 {
		pull = nil
	}

	// Accept engine to be nil, and ignore the disabled error.
	router, _ := c.actors.Router(ctx)
	var owner func(context.Context, string, string) (*api.LookupActorResponse, error)
	if placement, err := c.actors.Placement(ctx); err == nil && pull != nil {
		owner = func(ctx context.Context, actorType, actorID string) (*api.LookupActorResponse, error) {
			lar, _, cancel, err := placement.LookupActor(ctx, &api.LookupActorRequest{ActorType: actorType, ActorID: actorID})
			if err != nil {
				return nil, err
			}
			// Only asked, not held: the reminder call takes its own lock.
			cancel(nil)
			return lar, nil
		}
	}
	for i := range c.clients {
		connectors[i] = &connector{
			req:      req,
			client:   c.clients[i],
			channels: c.channels,
			actors:   router,
			wfengine: c.wfengine,
			owner:    owner,

			pull:              pull,
			pullTypes:         pullTypes,
			supportsPullSlots: c.supportsPullSlots,
		}
		if i < len(c.addresses) {
			connectors[i].addr = c.addresses[i]
		}
		runners[i] = connectors[i].run
	}

	return concurrency.NewRunnerManager(runners...).Run(ctx)
}

// pullTypes returns the actor types this sidecar pull-dispatches. Each type
// needs a per-sidecar cap to report free slots against.
func (c *Cluster) pullTypes() map[string]pullType {
	if !c.supportsPullSlots {
		if c.workflowSpec.HasPullDispatch() {
			log.Warnf("Pull dispatch is configured but not every scheduler in %v supports it: activities and workflows use regular dispatch until they all do", c.addresses)
		}
		return nil
	}
	if c.pull == nil || c.wfengine == nil {
		return nil
	}

	types := make(map[string]pullType, 2)
	if c.workflowSpec.HasPullActivityDispatch() && c.workflowSpec.GetMaxConcurrentActivityInvocations() != nil {
		types[c.wfengine.ActivityActorType()] = pullType{free: c.wfengine.ActivityFreeSlots}
	}
	if v := c.workflowSpec.GetMaxConcurrentWorkflowInvocations(); v != nil && c.workflowSpec.HasPullWorkflowDispatch() {
		types[c.wfengine.WorkflowActorType()] = pullType{workflow: c.pull.workflowSlots(*v)}
	}
	return types
}

func (c *Cluster) buildConcurrencyLimits() []*schedulerv1pb.ConcurrencyLimit {
	if c.workflowSpec == nil || c.wfengine == nil {
		return nil
	}

	var limits []*schedulerv1pb.ConcurrencyLimit

	workflowActor := &schedulerv1pb.ConcurrencyLimitActor{Type: c.wfengine.WorkflowActorType()}
	activityActor := &schedulerv1pb.ConcurrencyLimitActor{Type: c.wfengine.ActivityActorType()}

	if v := c.workflowSpec.GetGlobalMaxConcurrentWorkflowInvocations(); v != nil {
		limits = append(limits, &schedulerv1pb.ConcurrencyLimit{
			Target:        &schedulerv1pb.ConcurrencyLimit_Actor{Actor: workflowActor},
			MaxConcurrent: *v,
		})
	}

	if v := c.workflowSpec.GetGlobalMaxConcurrentActivityInvocations(); v != nil {
		limits = append(limits, &schedulerv1pb.ConcurrencyLimit{
			Target:        &schedulerv1pb.ConcurrencyLimit_Actor{Actor: activityActor},
			MaxConcurrent: *v,
		})
	}

	for _, l := range c.workflowSpec.WorkflowConcurrencyLimits {
		if l.Name == nil || l.MaxConcurrent == nil || *l.MaxConcurrent <= 0 {
			continue
		}
		limits = append(limits, &schedulerv1pb.ConcurrencyLimit{
			Target:        &schedulerv1pb.ConcurrencyLimit_Actor{Actor: workflowActor},
			Name:          l.Name,
			MaxConcurrent: *l.MaxConcurrent,
		})
	}

	for _, l := range c.workflowSpec.ActivityConcurrencyLimits {
		if l.Name == nil || l.MaxConcurrent == nil || *l.MaxConcurrent <= 0 {
			continue
		}
		limits = append(limits, &schedulerv1pb.ConcurrencyLimit{
			Target:        &schedulerv1pb.ConcurrencyLimit_Actor{Actor: activityActor},
			Name:          l.Name,
			MaxConcurrent: *l.MaxConcurrent,
		})
	}

	return limits
}
