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
	"github.com/dapr/dapr/pkg/actors/targets"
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
		s.stateETags(req.ActorType, req.ActorID).Set(key, nil)
		return &api.StateResponse{}, nil
	}
	s.stateETags(req.ActorType, req.ActorID).Set(key, resp.ETag)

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

	etags := s.stateETags(req.ActorType, req.ActorID)
	bulkRes := make(api.BulkStateResponse, len(res))
	for _, r := range res {
		if r.Error != "" {
			return nil, fmt.Errorf("failed to retrieve key '%s': %s", r.Key, r.Error)
		}
		etags.Set(r.Key, r.ETag)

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

	etags := s.stateETags(req.ActorType, req.ActorID)
	conditionOnSeenETags(etags, operations)

	if err := s.executeStateStoreTransaction(ctx, req.ActorType, operations, metadata); err != nil {
		// On failure (including an ETag mismatch) keep the recorded ETags: the
		// activation must read the state again before it can write it.
		return err
	}

	s.refreshETags(ctx, req.ActorType, etags, operations, metadata)
	return nil
}

// conditionOnSeenETags sets, on every operation that carries no ETag of its
// own, the ETag this activation last saw for its key, so the write fails if
// the key changed since (see targets.StateETags). Keys the activation has not
// seen are written unconditionally.
func conditionOnSeenETags(etags *targets.StateETags, operations []contribstate.TransactionalStateOperation) {
	if etags == nil {
		return
	}
	for i, op := range operations {
		switch o := op.(type) {
		case contribstate.SetRequest:
			if o.ETag == nil {
				if etag, ok := etags.Get(o.Key); ok {
					o.ETag = &etag
					operations[i] = o
				}
			}
		case contribstate.DeleteRequest:
			if o.ETag == nil {
				if etag, ok := etags.Get(o.Key); ok {
					o.ETag = &etag
					operations[i] = o
				}
			}
		}
	}
}

// refreshETags records the ETags of the keys a committed transaction wrote.
// Stores do not return the new ETag of a write, so the written keys are read
// back; if that fails the keys are forgotten, and their next write is
// unconditional.
func (s *state) refreshETags(ctx context.Context, actorType string, etags *targets.StateETags, operations []contribstate.TransactionalStateOperation, metadata map[string]string) {
	if etags == nil {
		return
	}
	reqs := make([]contribstate.GetRequest, 0, len(operations))
	for _, op := range operations {
		switch o := op.(type) {
		case contribstate.SetRequest:
			reqs = append(reqs, contribstate.GetRequest{Key: o.Key, Metadata: metadata})
		case contribstate.DeleteRequest:
			etags.Set(o.Key, nil)
		}
	}
	if len(reqs) == 0 {
		return
	}
	forget := func() {
		for _, r := range reqs {
			etags.Set(r.Key, nil)
		}
	}
	_, store, err := s.resolver.Resolve(actorType)
	if err != nil {
		forget()
		return
	}
	res, err := store.BulkGet(ctx, reqs, contribstate.BulkGetOpts{})
	if err != nil {
		forget()
		return
	}
	forget()
	for _, r := range res {
		if r.Error == "" {
			etags.Set(r.Key, r.ETag)
		}
	}
}

func (s *state) executeStateStoreTransaction(ctx context.Context, actorType string, operations []contribstate.TransactionalStateOperation, metadata map[string]string) error {
	storeName, store, err := s.resolver.Resolve(actorType)
	if err != nil {
		return err
	}

	if maxMulti, ok := store.(contribstate.TransactionalStoreMultiMaxSize); ok {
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

// stateETags returns the ETags tracked by the actor's current activation, if any.
func (s *state) stateETags(actorType, actorID string) *targets.StateETags {
	if s.table == nil {
		return nil
	}
	return s.table.StateETags(actorType, actorID)
}

func (s *state) constructActorStateKey(actorKey, actorID string) string {
	return key.ConstructComposite(s.appID, actorKey, actorID)
}
