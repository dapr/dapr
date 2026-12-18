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

// Package reporttest is an in-memory actor state for tests of report rows.
package reporttest

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	contribstate "github.com/dapr/components-contrib/state"
	actorsapi "github.com/dapr/dapr/pkg/actors/api"
	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/state"
	statefake "github.com/dapr/dapr/pkg/actors/state/fake"
)

// State is an in-memory actor state with ETags. Values are stored as JSON.
type State struct {
	lock  sync.Mutex
	rows  map[string]row
	etag  int
	Fail  error
	Metas []map[string]string
	Ops   int
	// BeforeWrite, when set, runs once before the next write, as a
	// concurrent writer would.
	BeforeWrite func()
}

type row struct {
	data []byte
	etag string
}

func New() *State {
	return &State{rows: make(map[string]row)}
}

func key(actorType, actorID, k string) string {
	return actorType + "||" + actorID + "||" + k
}

// Actors returns a fake actors.Interface whose State is s.
func (s *State) Actors() *actorsfake.Fake {
	return actorsfake.New().WithState(func(context.Context) (state.Interface, error) {
		return statefake.New().
			WithGetFn(s.get).
			WithTransactionalStateOperationFn(s.transact), nil
	})
}

// Put stores a raw value, as a peer would.
func (s *State) Put(actorType, actorID, k string, v any) {
	s.lock.Lock()
	defer s.lock.Unlock()
	b, _ := json.Marshal(v)
	s.etag++
	s.rows[key(actorType, actorID, k)] = row{data: b, etag: strconv.Itoa(s.etag)}
}

// Raw returns the stored value, or nil.
func (s *State) Raw(actorType, actorID, k string) []byte {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.rows[key(actorType, actorID, k)].data
}

func (s *State) get(_ context.Context, req *actorsapi.GetStateRequest, _ bool) (*actorsapi.StateResponse, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.Ops++
	if s.Fail != nil {
		return nil, s.Fail
	}
	r, ok := s.rows[key(req.ActorType, req.ActorID, req.Key)]
	if !ok {
		return &actorsapi.StateResponse{}, nil
	}
	etag := r.etag
	return &actorsapi.StateResponse{Data: r.data, ETag: &etag}, nil
}

func (s *State) transact(_ context.Context, _ bool, req *actorsapi.TransactionalRequest, _ bool) error {
	if before := s.takeBeforeWrite(); before != nil {
		before()
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	s.Ops++
	if s.Fail != nil {
		return s.Fail
	}
	for _, op := range req.Operations {
		switch r := op.Request.(type) {
		case actorsapi.TransactionalUpsert:
			k := key(req.ActorType, req.ActorID, r.Key)
			cur, ok := s.rows[k]
			if r.ETag != nil && (!ok || cur.etag != *r.ETag) {
				return contribstate.NewETagError(contribstate.ETagMismatch, nil)
			}
			if r.ETag == nil && r.FirstWrite && ok {
				return contribstate.NewETagError(contribstate.ETagMismatch, nil)
			}
			b, err := json.Marshal(r.Value)
			if err != nil {
				return err
			}
			s.Metas = append(s.Metas, r.Metadata)
			s.etag++
			s.rows[k] = row{data: b, etag: strconv.Itoa(s.etag)}
		case actorsapi.TransactionalDelete:
			k := key(req.ActorType, req.ActorID, r.Key)
			if cur, ok := s.rows[k]; r.ETag != nil && ok && cur.etag != *r.ETag {
				return contribstate.NewETagError(contribstate.ETagMismatch, nil)
			}
			delete(s.rows, k)
		}
	}
	return nil
}

func (s *State) takeBeforeWrite() func() {
	s.lock.Lock()
	defer s.lock.Unlock()
	fn := s.BeforeWrite
	s.BeforeWrite = nil
	return fn
}

// BlockingActors returns a fake actors.Interface whose state reads close
// blocked once and then wait for their context, as a stalled store does.
func BlockingActors(s *State, blocked chan struct{}) *actorsfake.Fake {
	var once sync.Once
	return actorsfake.New().WithState(func(context.Context) (state.Interface, error) {
		return statefake.New().
			WithGetFn(func(ctx context.Context, _ *actorsapi.GetStateRequest, _ bool) (*actorsapi.StateResponse, error) {
				once.Do(func() { close(blocked) })
				<-ctx.Done()
				return nil, ctx.Err()
			}).
			WithTransactionalStateOperationFn(s.transact), nil
	})
}

// SlowActors returns a fake actors.Interface whose state writes each take
// delay first, as a slow store does, and end early when their context does.
func SlowActors(s *State, delay time.Duration) *actorsfake.Fake {
	return actorsfake.New().WithState(func(context.Context) (state.Interface, error) {
		return statefake.New().
			WithGetFn(s.get).
			WithTransactionalStateOperationFn(func(ctx context.Context, ignoreHosted bool, req *actorsapi.TransactionalRequest, lock bool) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(delay):
				}
				return s.transact(ctx, ignoreHosted, req, lock)
			}), nil
	})
}
