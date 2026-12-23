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

package state_test

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dapr/components-contrib/metadata"
	contribstate "github.com/dapr/components-contrib/state"
	inmemory "github.com/dapr/components-contrib/state/in-memory"
	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/apis/common"
	compapi "github.com/dapr/dapr/pkg/apis/components/v1alpha1"
	stateLoader "github.com/dapr/dapr/pkg/components/state"
	"github.com/dapr/dapr/pkg/config"
	"github.com/dapr/dapr/pkg/encryption"
	"github.com/dapr/dapr/pkg/modes"
	outboxfake "github.com/dapr/dapr/pkg/outbox/fake"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	rterrors "github.com/dapr/dapr/pkg/runtime/errors"
	"github.com/dapr/dapr/pkg/runtime/meta"
	"github.com/dapr/dapr/pkg/runtime/mock"
	"github.com/dapr/dapr/pkg/runtime/processor"
	"github.com/dapr/dapr/pkg/runtime/processor/state"
	"github.com/dapr/dapr/pkg/runtime/registry"
	"github.com/dapr/dapr/pkg/security/fake"
	daprt "github.com/dapr/dapr/pkg/testing"
	"github.com/dapr/kit/logger"
)

func TestInitState(t *testing.T) {
	reg := registry.New(registry.NewOptions().WithStateStores(stateLoader.NewRegistry()))
	compStore := compstore.New()
	proc := processor.New(processor.Options{
		Registry:       reg,
		ComponentStore: compStore,
		GlobalConfig:   new(config.Configuration),
		Meta:           meta.New(meta.Options{Mode: modes.StandaloneMode}),
		Security:       fake.New(),
		Outbox:         outboxfake.New(),
	})

	bytes := make([]byte, 32)
	rand.Read(bytes)

	primaryKey := hex.EncodeToString(bytes)

	mockStateComponent := func(name string) compapi.Component {
		return compapi.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Spec: compapi.ComponentSpec{
				Type:    "state.mockState",
				Version: "v1",
				Metadata: []common.NameValuePair{
					{
						Name: "actorstatestore",
						Value: common.DynamicValue{
							JSON: apiextv1.JSON{Raw: []byte("true")},
						},
					},
					{
						Name: "primaryEncryptionKey",
						Value: common.DynamicValue{
							JSON: apiextv1.JSON{Raw: []byte(primaryKey)},
						},
					},
				},
			},
			Auth: compapi.Auth{
				SecretStore: "mockSecretStore",
			},
		}
	}

	t.Run("test init state store", func(t *testing.T) {
		// setup
		initMockStateStoreForRegistry(reg, "noerror", primaryKey, nil)

		// act
		err := proc.Init(t.Context(), mockStateComponent("noerror"))

		// assert
		require.NoError(t, err, "expected no error")
	})

	t.Run("test init state store error", func(t *testing.T) {
		// setup
		initMockStateStoreForRegistry(reg, "error", primaryKey, assert.AnError)

		// act
		err := proc.Init(t.Context(), mockStateComponent("error"))

		// assert
		require.Error(t, err, "expected error")
		assert.Equal(t, err.Error(), rterrors.NewInit(rterrors.InitComponentFailure, "error (state.mockState/v1)", assert.AnError).Error(), "expected error strings to match")
	})

	t.Run("test init state store, encryption not enabled", func(t *testing.T) {
		// setup
		initMockStateStoreForRegistry(reg, "noencryption", primaryKey, nil)

		// act
		err := proc.Init(t.Context(), mockStateComponent("noencryption"))
		ok := encryption.EncryptedStateStore("noencryption")

		// assert
		require.NoError(t, err)
		assert.False(t, ok)
	})

	t.Run("test init state store, encryption enabled", func(t *testing.T) {
		// setup
		initMockStateStoreForRegistry(reg, "encryption", primaryKey, nil)

		compStore.AddSecretStore("mockSecretStore", &mock.SecretStore{})

		err := proc.Init(t.Context(), mockStateComponent("encryption"))
		ok := encryption.EncryptedStateStore("encryption")

		// assert
		require.NoError(t, err)
		assert.True(t, ok)
	})
}

// A state store which is closed and initialized again with the same name, as
// a hot reload update or a delete and re-create does, must use the encryption
// keys of the new spec.
func TestReloadStateEncryption(t *testing.T) {
	reg := registry.New(registry.NewOptions().WithStateStores(stateLoader.NewRegistry()))
	reg.StateStores().RegisterComponent(inmemory.NewInMemoryStateStore, "in-memory")
	compStore := compstore.New()
	compStore.AddSecretStore("mockSecretStore", &mock.SecretStore{})
	proc := processor.New(processor.Options{
		Registry:       reg,
		ComponentStore: compStore,
		GlobalConfig:   new(config.Configuration),
		Meta:           meta.New(meta.Options{Mode: modes.StandaloneMode}),
		Security:       fake.New(),
		Outbox:         outboxfake.New(),
	})

	newKey := func() string {
		bytes := make([]byte, 32)
		rand.Read(bytes)
		return hex.EncodeToString(bytes)
	}

	stateComponent := func(name, keyName, key string) compapi.Component {
		comp := compapi.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Spec: compapi.ComponentSpec{
				Type:    "state.in-memory",
				Version: "v1",
			},
			Auth: compapi.Auth{
				SecretStore: "mockSecretStore",
			},
		}
		if key != "" {
			comp.Spec.Metadata = []common.NameValuePair{
				{
					Name: "primaryEncryptionKey",
					Value: common.DynamicValue{
						JSON: apiextv1.JSON{Raw: []byte(key)},
					},
					SecretKeyRef: common.SecretKeyRef{
						Name: keyName,
					},
				},
			}
		}
		return comp
	}

	t.Run("close removes the encryption keys", func(t *testing.T) {
		comp := stateComponent("closed", "key-a", newKey())
		require.NoError(t, proc.Init(t.Context(), comp))
		require.True(t, encryption.EncryptedStateStore("closed"))

		require.NoError(t, proc.Close(t.Context(), comp))

		assert.False(t, encryption.EncryptedStateStore("closed"))
	})

	t.Run("reload with a new primary key encrypts with the new key", func(t *testing.T) {
		oldComp := stateComponent("rotated", "key-a", newKey())
		require.NoError(t, proc.Init(t.Context(), oldComp))
		require.NoError(t, proc.Close(t.Context(), oldComp))
		require.NoError(t, proc.Init(t.Context(), stateComponent("rotated", "key-b", newKey())))

		enc, err := encryption.TryEncryptValue("rotated", []byte("value"))
		require.NoError(t, err)
		assert.True(t, strings.HasSuffix(string(enc), "||key-b"), "value was not encrypted with the new key: %s", enc)
	})

	t.Run("reload without a primary key disables encryption", func(t *testing.T) {
		oldComp := stateComponent("disabled", "key-a", newKey())
		require.NoError(t, proc.Init(t.Context(), oldComp))
		require.NoError(t, proc.Close(t.Context(), oldComp))
		require.NoError(t, proc.Init(t.Context(), stateComponent("disabled", "", "")))

		assert.False(t, encryption.EncryptedStateStore("disabled"))
	})

	// A failed init is not followed by a Close, so the next init of the same
	// name must not keep the keys it registered.
	t.Run("init after a failed init uses the new keys", func(t *testing.T) {
		oldKey := newKey()
		failingStore := new(daprt.MockStateStore)
		failingStore.On("Init", contribstate.Metadata{Base: metadata.Base{
			Name: "reinit",
			Properties: map[string]string{
				"primaryEncryptionKey": oldKey,
			},
		}}).Return(assert.AnError)
		reg.StateStores().RegisterComponent(
			func(_ logger.Logger) contribstate.Store {
				return failingStore
			},
			"failing",
		)

		oldComp := stateComponent("reinit", "key-a", oldKey)
		oldComp.Spec.Type = "state.failing"
		require.Error(t, proc.Init(t.Context(), oldComp))
		require.NoError(t, proc.Init(t.Context(), stateComponent("reinit", "key-b", newKey())))

		enc, err := encryption.TryEncryptValue("reinit", []byte("value"))
		require.NoError(t, err)
		assert.True(t, strings.HasSuffix(string(enc), "||key-b"), "value was not encrypted with the new key: %s", enc)
	})
}

func TestActorStateStore(t *testing.T) {
	newProc := func(t *testing.T, kicks *atomic.Int64) (*processor.Processor, *compstore.ComponentStore) {
		t.Helper()

		reg := registry.New(registry.NewOptions().WithStateStores(stateLoader.NewRegistry()))
		reg.StateStores().RegisterComponent(
			inmemory.NewInMemoryStateStore,
			"in-memory",
		)

		compStore := compstore.New()
		proc := processor.New(processor.Options{
			Registry:       reg,
			ComponentStore: compStore,
			GlobalConfig:   new(config.Configuration),
			Meta:           meta.New(meta.Options{Mode: modes.StandaloneMode}),
			Security:       fake.New(),
			Outbox:         outboxfake.New(),
			ActorsEnabled:  true,
			Actors: actorsfake.New().WithOnActorStateStoreChanged(func() {
				kicks.Add(1)
			}),
		})
		return proc, compStore
	}

	comp := func(name string, marked bool) compapi.Component {
		c := compapi.Component{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: compapi.ComponentSpec{
				Type:    "state.in-memory",
				Version: "v1",
			},
		}
		if marked {
			c.Spec.Metadata = []common.NameValuePair{{
				Name:  "actorStateStore",
				Value: common.DynamicValue{JSON: apiextv1.JSON{Raw: []byte(`"true"`)}},
			}}
		}
		return c
	}

	t.Run("init marks the compstore slot and notifies", func(t *testing.T) {
		var kicks atomic.Int64
		proc, compStore := newProc(t, &kicks)

		require.NoError(t, proc.Init(t.Context(), comp("mystore", true)))

		_, name, ok := compStore.GetStateStoreActor()
		require.True(t, ok)
		assert.Equal(t, "mystore", name)
		assert.Equal(t, int64(1), kicks.Load())

		name, ok = proc.State().ActorStateStoreName()
		require.True(t, ok)
		assert.Equal(t, "mystore", name)
	})

	// Any state store may be bound to actor types, and may be initialized
	// outside the hot reload reconciler, for example once the secret store it
	// waits for is loaded, so its init notifies the actor runtime too.
	t.Run("unmarked store does not touch the slot and notifies on init", func(t *testing.T) {
		var kicks atomic.Int64
		proc, compStore := newProc(t, &kicks)

		require.NoError(t, proc.Init(t.Context(), comp("plain", false)))

		_, _, ok := compStore.GetStateStoreActor()
		assert.False(t, ok)
		assert.Equal(t, int64(1), kicks.Load())

		require.NoError(t, proc.Close(t.Context(), comp("plain", false)))
		assert.Equal(t, int64(1), kicks.Load())
	})

	// The actor runtime must observe a single revision change per init, or
	// it could act on an intermediate one and then again on the final one.
	t.Run("init changes the store revision once", func(t *testing.T) {
		for _, marked := range []bool{true, false} {
			var kicks atomic.Int64
			proc, compStore := newProc(t, &kicks)

			// The component store is empty, so a single change is revision 1.
			require.NoError(t, proc.Init(t.Context(), comp("mystore", marked)))
			assert.Equal(t, uint64(1), compStore.GetStateStoreRevision("mystore"), "marked=%t", marked)
		}
	})

	t.Run("duplicate actor state store surfaces an init error", func(t *testing.T) {
		var kicks atomic.Int64
		proc, compStore := newProc(t, &kicks)

		require.NoError(t, proc.Init(t.Context(), comp("mystore", true)))
		err := proc.Init(t.Context(), comp("otherstore", true))
		require.ErrorContains(t, err, "detected duplicate actor state store: mystore and otherstore")

		_, name, ok := compStore.GetStateStoreActor()
		require.True(t, ok)
		assert.Equal(t, "mystore", name)
		// The failed init does not notify.
		assert.Equal(t, int64(1), kicks.Load())
	})

	t.Run("close clears the slot and allows a different store", func(t *testing.T) {
		var kicks atomic.Int64
		proc, compStore := newProc(t, &kicks)

		require.NoError(t, proc.Init(t.Context(), comp("mystore", true)))
		require.NoError(t, proc.Close(t.Context(), comp("mystore", true)))

		_, _, ok := compStore.GetStateStoreActor()
		assert.False(t, ok)
		_, ok = proc.State().ActorStateStoreName()
		assert.False(t, ok)

		require.NoError(t, proc.Init(t.Context(), comp("otherstore", true)))
		_, name, ok := compStore.GetStateStoreActor()
		require.True(t, ok)
		assert.Equal(t, "otherstore", name)
		// Close does not notify; the second init does.
		assert.Equal(t, int64(2), kicks.Load())
	})
}

func initMockStateStoreForRegistry(reg *registry.Registry, name, encryptKey string, e error) *daprt.MockStateStore {
	mockStateStore := new(daprt.MockStateStore)

	reg.StateStores().RegisterComponent(
		func(_ logger.Logger) contribstate.Store {
			return mockStateStore
		},
		"mockState",
	)

	expectedMetadata := contribstate.Metadata{Base: metadata.Base{
		Name: name,
		Properties: map[string]string{
			"actorstatestore":      "true",
			"primaryEncryptionKey": encryptKey,
		},
	}}
	expectedMetadataUppercase := contribstate.Metadata{Base: metadata.Base{
		Name: name,
		Properties: map[string]string{
			"ACTORSTATESTORE":      "true",
			"primaryEncryptionKey": encryptKey,
		},
	}}

	mockStateStore.On("Init", expectedMetadata).Return(e)
	mockStateStore.On("Init", expectedMetadataUppercase).Return(e)

	return mockStateStore
}

func TestIsActorStateStore(t *testing.T) {
	tests := map[string]struct {
		props map[string]string
		want  bool
	}{
		"no property":           {props: map[string]string{"other": "true"}, want: false},
		"true":                  {props: map[string]string{"actorStateStore": "true"}, want: true},
		"case-insensitive name": {props: map[string]string{"ACTORSTATESTORE": "1"}, want: true},
		"false":                 {props: map[string]string{"actorStateStore": "false"}, want: false},
		"empty":                 {props: map[string]string{"actorStateStore": ""}, want: false},
		"not a boolean":         {props: map[string]string{"actorStateStore": "maybe"}, want: false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, state.IsActorStateStore(test.props))
		})
	}

	// Map iteration order is random, so names differing only in case must not
	// decide the result by whichever is visited first.
	t.Run("case-variant names, one is truthy", func(t *testing.T) {
		props := map[string]string{"actorStateStore": "false", "ACTORSTATESTORE": "true", "ActorStateStore": "0"}
		for range 100 {
			require.True(t, state.IsActorStateStore(props))
		}
	})
}
