/*
Copyright 2023 The Dapr Authors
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
	"fmt"
	"strings"
	"sync"

	contribstate "github.com/dapr/components-contrib/state"
	compapi "github.com/dapr/dapr/pkg/apis/components/v1alpha1"
	compstate "github.com/dapr/dapr/pkg/components/state"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	"github.com/dapr/dapr/pkg/encryption"
	"github.com/dapr/dapr/pkg/outbox"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	rterrors "github.com/dapr/dapr/pkg/runtime/errors"
	"github.com/dapr/dapr/pkg/runtime/meta"
	"github.com/dapr/kit/logger"
	kitstrings "github.com/dapr/kit/strings"
)

const (
	PropertyKeyActorStateStore = "actorstatestore"
)

var log = logger.NewLogger("dapr.runtime.processor.state")

// IsActorStateStoreKey reports whether a metadata property name is the
// "actorStateStore" property, which is matched case-insensitively.
func IsActorStateStoreKey(name string) bool {
	return strings.EqualFold(name, PropertyKeyActorStateStore)
}

// IsActorStateStore reports whether the metadata properties of a state store
// mark it as the actor state store: its "actorStateStore" property, matched
// case-insensitively, is truthy. Names differing only in case are separate
// properties; the store is marked if any of them is truthy, so the result does
// not depend on map iteration order. The hot reload reconciler applies the
// same check before processing a component, so both must agree.
func IsActorStateStore(props map[string]string) bool {
	for k, v := range props {
		if IsActorStateStoreKey(k) && kitstrings.IsTruthy(v) {
			return true
		}
	}
	return false
}

// Actors is the subset of the actor runtime which is notified when a
// component becomes the actor state store.
type Actors interface {
	OnActorStateStoreChanged()
}

type Options struct {
	Registry       *compstate.Registry
	ComponentStore *compstore.ComponentStore
	Meta           *meta.Meta
	ActorsEnabled  bool
	Outbox         outbox.Outbox
	Actors         Actors
}

type state struct {
	registry  *compstate.Registry
	compStore *compstore.ComponentStore
	meta      *meta.Meta
	lock      sync.RWMutex

	actorsEnabled bool
	outbox        outbox.Outbox
	actors        Actors
}

func New(opts Options) *state {
	return &state{
		registry:      opts.Registry,
		compStore:     opts.ComponentStore,
		meta:          opts.Meta,
		actorsEnabled: opts.ActorsEnabled,
		outbox:        opts.Outbox,
		actors:        opts.Actors,
	}
}

func (s *state) Init(ctx context.Context, comp compapi.Component) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	fName := comp.LogName()

	store, err := s.registry.Create(comp.Spec.Type, comp.Spec.Version, fName)
	if err != nil {
		diag.DefaultMonitoring.ComponentInitFailed(comp.Spec.Type, "creation", comp.Name)
		return rterrors.NewInit(rterrors.CreateComponentFailure, fName, err)
	}

	if store == nil {
		return nil
	}

	secretStoreName := s.meta.AuthSecretStoreOrDefault(&comp)

	secretStore, _ := s.compStore.GetSecretStore(secretStoreName)

	encKeys, err := encryption.ComponentEncryptionKey(comp, secretStore)
	if err != nil {
		diag.DefaultMonitoring.ComponentInitFailed(comp.Spec.Type, "creation", comp.Name)
		return rterrors.NewInit(rterrors.CreateComponentFailure, fName, err)
	}

	// An earlier init of this name which failed is never closed, so drop any
	// keys it left behind.
	encryption.RemoveEncryptedStateStore(comp.Name)

	if encKeys.Primary.Key != "" {
		ok := encryption.AddEncryptedStateStore(comp.Name, encKeys)
		if ok {
			log.Infof("Automatic encryption enabled for state store %s", comp.Name)
			log.Info("WARNING: Automatic state store encryption should never be used to store more than 4 billion items in the state store (including updates). Storing more items than that can cause the private key to be exposed.")
		}
	}

	meta, err := s.meta.ToBaseMetadata(comp)
	if err != nil {
		diag.DefaultMonitoring.ComponentInitFailed(comp.Spec.Type, "init", comp.Name)
		return rterrors.NewInit(rterrors.InitComponentFailure, fName, err)
	}

	props := meta.Properties

	err = store.Init(ctx, contribstate.Metadata{Base: meta})
	if err != nil {
		diag.DefaultMonitoring.ComponentInitFailed(comp.Spec.Type, "init", comp.Name)
		return rterrors.NewInit(rterrors.InitComponentFailure, fName, err)
	}

	// when placement address list is not empty, set specified actor store.
	// AddStateStoreActor also adds the store, so the store is added once and
	// its revision changes once.
	if s.actorsEnabled && IsActorStateStore(props) {
		if err = s.compStore.AddStateStoreActor(comp.Name, store); err != nil {
			diag.DefaultMonitoring.ComponentInitFailed(comp.Spec.Type, "init", comp.Name)
			return rterrors.NewInit(rterrors.InitComponentFailure, fName, err)
		}
		log.Info("Using '" + comp.Name + "' as actor state store")
	} else {
		s.compStore.AddStateStore(comp.Name, store)
	}

	// Notify the actor runtime directly on the add side, of any state store:
	// besides the actor state store, a state store may be bound to actor
	// types. Components parked behind a not-yet-loaded secret store are
	// initialized outside the hot reload reconciler, so its notification does
	// not cover them. Notifications coalesce, so double notification via the
	// reconciler is harmless. The remove side is only notified by the
	// reconciler, once a remove or update has fully settled.
	if s.actorsEnabled && s.actors != nil {
		s.actors.OnActorStateStoreChanged()
	}

	err = compstate.SaveStateConfiguration(comp.Name, props)
	if err != nil {
		diag.DefaultMonitoring.ComponentInitFailed(comp.Spec.Type, "init", comp.Name)

		wrapError := fmt.Errorf("failed to save lock keyprefix: %s", err.Error())

		return rterrors.NewInit(rterrors.InitComponentFailure, fName, wrapError)
	}

	s.outbox.AddOrUpdateOutbox(comp)

	diag.DefaultMonitoring.ComponentInitialized(comp.Spec.Type)

	return nil
}

func (s *state) Close(comp compapi.Component) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	// A reload closes and then initializes the store again under the same
	// name, so the keys of the old spec must not outlive it.
	encryption.RemoveEncryptedStateStore(comp.Name)

	ss, ok := s.compStore.GetStateStore(comp.Name)
	if !ok {
		return nil
	}

	defer s.compStore.DeleteStateStore(comp.Name)

	err := ss.Close()
	if err != nil {
		return err
	}

	return nil
}

func (s *state) ActorStateStoreName() (string, bool) {
	_, name, ok := s.compStore.GetStateStoreActor()
	return name, ok
}
