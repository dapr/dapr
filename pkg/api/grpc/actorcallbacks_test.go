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

package grpc

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/callbackstream"
	"github.com/dapr/dapr/pkg/channel/http"
	"github.com/dapr/dapr/pkg/config"
	"github.com/dapr/dapr/pkg/config/protocol"
	"github.com/dapr/dapr/pkg/runtime/channels"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	"github.com/dapr/dapr/pkg/runtime/registry"
)

func TestActorCallbackStream(t *testing.T) {
	t.Parallel()

	mgr := callbackstream.NewManager()

	t.Run("nil channels returns nil", func(t *testing.T) {
		t.Parallel()
		a := &api{}
		assert.Nil(t, a.actorCallbackStream())
	})

	t.Run("no app channel returns runtime manager", func(t *testing.T) {
		t.Parallel()
		chs := channels.New(channels.Options{
			Registry:            registry.New(registry.NewOptions()),
			ComponentStore:      compstore.New(),
			GlobalConfig:        &config.Configuration{},
			ActorCallbackStream: mgr,
		})
		a := &api{channels: chs}
		assert.Same(t, mgr, a.actorCallbackStream())
	})

	t.Run("HTTP app channel returns runtime manager", func(t *testing.T) {
		t.Parallel()
		chs := channels.New(channels.Options{
			Registry:       registry.New(registry.NewOptions()),
			ComponentStore: compstore.New(),
			GlobalConfig:   &config.Configuration{},
			AppConnectionConfig: config.AppConnectionConfig{
				ChannelAddress: "127.0.0.1",
				Port:           5001,
				Protocol:       protocol.HTTPProtocol,
			},
			ActorCallbackStream: mgr,
		})
		require.NoError(t, chs.Refresh())
		require.IsType(t, (*http.Channel)(nil), chs.AppChannel())

		a := &api{channels: chs}
		assert.Same(t, mgr, a.actorCallbackStream())
	})
}
