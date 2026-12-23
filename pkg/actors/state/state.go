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

package state

import (
	"context"
	"errors"
	"fmt"
	"strings"

	contribstate "github.com/dapr/components-contrib/state"
	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/internal/key"
	"github.com/dapr/dapr/pkg/actors/internal/placement"
	"github.com/dapr/dapr/pkg/actors/table"
	compstate "github.com/dapr/dapr/pkg/components/state"
	"github.com/dapr/dapr/pkg/messages"
	"github.com/dapr/dapr/pkg/resiliency"
)

const (
	metadataPartitionKey = "partitionKey"

	errStateStoreNotConfigured = `actors: state store does not exist or incorrectly configured. Have you set the property '{"name": "actorStateStore", "value": "true"}' in your state store component file?`
)

var ErrTransactionsTooManyOperations = errors.New("the transaction contains more operations than supported by the state store")

type Interface interface {
	// Get retrieves actor state.
	Get(ctx context.Context, req *api.GetStateRequest, lock bool) (*api.StateResponse, error)

	// GetBulk retrieves actor state in bulk.
	GetBulk(ctx context.Context, req *api.GetBulkStateRequest, lock bool) (api.BulkStateResponse, error)

	// TransactionalStateOperation performs a transactional state operation with the actor state store.
	TransactionalStateOperation(ctx context.Context, ignoreHosted bool, req *api.TransactionalRequest, lock bool) error
}

type Backend interface {
	contribstate.Store
	contribstate.TransactionalStore
}

// StoreResolver resolves the state store that holds an actor type's state.
type StoreResolver interface {
	Resolve(actorType string) (storeName string, store Backend, err error)
}

type Options struct {
	AppID         string
	StoreResolver StoreResolver
	Resiliency    resiliency.Provider
	Table         table.Interface
	Placement     placement.Interface

	// TODO: @joshvanl Remove in Dapr 1.12 when ActorStateTTL is finalized.
	StateTTLEnabled bool
}

type state struct {
	appID      string
	resolver   StoreResolver
	resiliency resiliency.Provider
	table      table.Interface
	placement  placement.Interface

	// TODO: @joshvanl Remove in Dapr 1.12 when ActorStateTTL is finalized.
	stateTTLEnabled bool
}

func New(opts Options) Interface {
	return &state{
		appID:           opts.AppID,
		resolver:        opts.StoreResolver,
		resiliency:      opts.Resiliency,
		table:           opts.Table,
		placement:       opts.Placement,
		stateTTLEnabled: opts.StateTTLEnabled,
	}
}

func (s *state) Get(ctx context.Context, req *api.GetStateRequest, lock bool) (*api.StateResponse, error) {
	if lock {
		var cancel context.CancelCauseFunc
		var err error
		ctx, cancel, err = s.placement.Lock(ctx, req.ActorType)
		if err != nil {
			return nil, err
		}
		defer cancel(nil)
	}

	storeName, store, err := s.resolver.Resolve(req.ActorType)
	if err != nil {
		return nil, err
	}

	actorKey := req.ActorKey()
	partitionKey := key.ConstructComposite(s.appID, actorKey)
	metadata := map[string]string{metadataPartitionKey: partitionKey}

	key := s.constructActorStateKey(actorKey, req.Key)

	policyRunner := resiliency.NewRunner[*contribstate.GetResponse](ctx,
		s.resiliency.ComponentOutboundPolicy(storeName, resiliency.Statestore),
	)
	storeReq := &contribstate.GetRequest{
		Key:      key,
		Metadata: metadata,
	}

	resp, err := policyRunner(func(ctx context.Context) (*contribstate.GetResponse, error) {
		return store.Get(ctx, storeReq)
	})
	if err != nil {
		return nil, err
	}

	if resp == nil {
		return &api.StateResponse{}, nil
	}

	return &api.StateResponse{
		Data:     resp.Data,
		Metadata: resp.Metadata,
		ETag:     resp.ETag,
	}, nil
}

func (s *state) GetBulk(ctx context.Context, req *api.GetBulkStateRequest, lock bool) (api.BulkStateResponse, error) {
	if lock {
		var cancel context.CancelCauseFunc
		var err error
		ctx, cancel, err = s.placement.Lock(ctx, req.ActorType)
		if err != nil {
			return nil, err
		}
		defer cancel(nil)
	}

	storeName, store, err := s.resolver.Resolve(req.ActorType)
	if err != nil {
		return nil, err
	}

	actorKey := req.ActorKey()
	baseKey := key.ConstructComposite(s.appID, actorKey)
	metadata := map[string]string{metadataPartitionKey: baseKey}

	bulkReqs := make([]contribstate.GetRequest, len(req.Keys))
	for i, key := range req.Keys {
		bulkReqs[i] = contribstate.GetRequest{
			Key:      s.constructActorStateKey(actorKey, key),
			Metadata: metadata,
		}
	}

	policyRunner := resiliency.NewRunner[[]contribstate.BulkGetResponse](ctx,
		s.resiliency.ComponentOutboundPolicy(storeName, resiliency.Statestore),
	)
	res, err := policyRunner(func(ctx context.Context) ([]contribstate.BulkGetResponse, error) {
		return store.BulkGet(ctx, bulkReqs, contribstate.BulkGetOpts{})
	})
	if err != nil {
		return nil, err
	}

	// Add the dapr separator to baseKey
	baseKey += api.DaprSeparator

	bulkRes := make(api.BulkStateResponse, len(res))
	for _, r := range res {
		if r.Error != "" {
			return nil, fmt.Errorf("failed to retrieve key '%s': %s", r.Key, r.Error)
		}

		// Trim the prefix from the key
		bulkRes[strings.TrimPrefix(r.Key, baseKey)] = api.BulkStateEntry{
			Data: r.Data,
			ETag: r.ETag,
		}
	}

	return bulkRes, nil
}

func (s *state) TransactionalStateOperation(ctx context.Context, ignoreHosted bool, req *api.TransactionalRequest, lock bool) error {
	if lock {
		var cancel context.CancelCauseFunc
		var err error
		ctx, cancel, err = s.placement.Lock(ctx, req.ActorType)
		if err != nil {
			return err
		}
		defer cancel(nil)
	}

	if !ignoreHosted && !s.table.ActorExists(req.ActorType, req.ActorID) {
		return messages.ErrActorInstanceMissing
	}

	operations := make([]contribstate.TransactionalStateOperation, len(req.Operations))
	baseKey := key.ConstructComposite(s.appID, req.ActorKey())
	metadata := map[string]string{metadataPartitionKey: baseKey}
	baseKey += api.DaprSeparator
	var err error
	for i, o := range req.Operations {
		operations[i], err = o.StateOperation(baseKey, api.StateOperationOpts{
			Metadata: metadata,
			// TODO: @joshvanl Remove in Dapr 1.12 when ActorStateTTL is finalized.
			StateTTLEnabled: s.stateTTLEnabled,
		})
		if err != nil {
			return err
		}
	}

	return s.executeStateStoreTransaction(ctx, req.ActorType, operations, metadata)
}

func (s *state) executeStateStoreTransaction(ctx context.Context, actorType string, operations []contribstate.TransactionalStateOperation, metadata map[string]string) error {
	storeName, store, err := s.resolver.Resolve(actorType)
	if err != nil {
		return err
	}

	if maxMulti, ok := compstate.As[contribstate.TransactionalStoreMultiMaxSize](store); ok {
		max := maxMulti.MultiMaxSize()
		if max > 0 && len(operations) > max {
			return ErrTransactionsTooManyOperations
		}
	}
	stateReq := &contribstate.TransactionalStateRequest{
		Operations: operations,
		Metadata:   metadata,
	}
	policyRunner := resiliency.NewRunner[struct{}](ctx,
		s.resiliency.ComponentOutboundPolicy(storeName, resiliency.Statestore),
	)
	_, err = policyRunner(func(ctx context.Context) (struct{}, error) {
		return struct{}{}, store.Multi(ctx, stateReq)
	})
	return err
}

func (s *state) constructActorStateKey(actorKey, actorID string) string {
	return key.ConstructComposite(s.appID, actorKey, actorID)
}
