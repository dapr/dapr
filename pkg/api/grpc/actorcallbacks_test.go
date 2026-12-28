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

	"github.com/dapr/dapr/pkg/actors/callbackstream"
	"github.com/dapr/dapr/pkg/config"
	"github.com/dapr/dapr/pkg/runtime/channels"
	"github.com/dapr/dapr/pkg/runtime/registry"
)

func TestActorCallbackStream(t *testing.T) {
	t.Parallel()

	t.Run("nil channels returns nil", func(t *testing.T) {
		t.Parallel()
		a := &api{}
		assert.Nil(t, a.actorCallbackStream())
	})

	t.Run("no app channel returns runtime manager", func(t *testing.T) {
		t.Parallel()
		mgr := callbackstream.NewManager()
		ch := channels.New(channels.Options{
			Registry:            registry.New(registry.NewOptions()),
			GlobalConfig:        new(config.Configuration),
			ActorCallbackStream: mgr,
		})
		a := &api{channels: ch}
		assert.Equal(t, mgr, a.actorCallbackStream())
	})
}
