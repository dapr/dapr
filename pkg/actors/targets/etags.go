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

package targets

import "sync"

// StateETags remembers, for one activation of an actor, the state store ETag
// of each state key as this activation last read or wrote it. Writes the app
// sends without an ETag are conditioned on it, so a write fails instead of
// overwriting state that changed since this activation saw it: a write from a
// stale activation of the same actor on another host (double activation), or
// a write the store applies late after its turn was abandoned. A new
// activation starts empty.
type StateETags struct {
	lock  sync.Mutex
	etags map[string]string
}

// ETagLookup is implemented by target factories whose actors track StateETags.
type ETagLookup interface {
	// StateETags returns the ETags of the actor's current activation, or nil
	// if the actor is not active.
	StateETags(actorID string) *StateETags
}

// Get returns the ETag recorded for a store key.
func (s *StateETags) Get(key string) (string, bool) {
	if s == nil {
		return "", false
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	etag, ok := s.etags[key]
	return etag, ok
}

// Set records the ETag of a store key; nil forgets the key (absent, or unknown).
func (s *StateETags) Set(key string, etag *string) {
	if s == nil {
		return
	}
	s.lock.Lock()
	defer s.lock.Unlock()
	if etag == nil || *etag == "" {
		delete(s.etags, key)
		return
	}
	if s.etags == nil {
		s.etags = make(map[string]string)
	}
	s.etags[key] = *etag
}
