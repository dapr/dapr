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

package actors

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/callbackstream"
	"github.com/dapr/dapr/pkg/actors/hostconfig"
	placementfake "github.com/dapr/dapr/pkg/actors/internal/placement/fake"
	"github.com/dapr/dapr/pkg/actors/internal/reentrancystore"
	actorstate "github.com/dapr/dapr/pkg/actors/state"
	"github.com/dapr/dapr/pkg/actors/table"
	"github.com/dapr/dapr/pkg/channel/http"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/compstore"
)

func newTestActorsForCallbackStream(t *testing.T) *actors {
	t.Helper()
	readyCh := make(chan struct{})
	close(readyCh)
	return &actors{
		disabled:        new(atomic.Pointer[error]),
		readyCh:         readyCh,
		closedCh:        make(chan struct{}),
		registerDoneCh:  make(chan struct{}),
		placement:       placementfake.New(),
		table:           table.New(table.Options{}),
		resiliency:      resiliency.New(log),
		reentrancyStore: reentrancystore.New(),
		stateResolver: actorstate.NewResolver(actorstate.ResolverOptions{
			Stores: compstore.New(),
		}),
	}
}

func TestRegisterHostedCallbackStreamWithHTTPAppChannel(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	httpCh := &http.Channel{}
	mgr := callbackstream.NewManager()

	t.Run("allows callback stream when HTTP app hosts no actors", func(t *testing.T) {
		t.Parallel()
		a := newTestActorsForCallbackStream(t)

		// Simulate HTTP /dapr/config returning no actor types (or 404).
		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			AppChannel: httpCh,
		}))

		// First stream registration succeeds.
		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor"},
			AppChannel:       httpCh,
			CallbackStream:   mgr,
		}))

		// A second stream registration or reconnect is not blocked by stream-hosted actors.
		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor2"},
			AppChannel:       httpCh,
			CallbackStream:   mgr,
		}))
	})

	t.Run("rejects callback stream when HTTP app hosts actors", func(t *testing.T) {
		t.Parallel()
		a := newTestActorsForCallbackStream(t)

		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"httpActor"},
			AppChannel:       httpCh,
		}))

		err := a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor"},
			AppChannel:       httpCh,
			CallbackStream:   mgr,
		})
		require.ErrorIs(t, err, ErrCallbackStreamWithHTTPActors)

		// Even an empty stream registration is rejected while HTTP actors are hosted.
		err = a.RegisterHosted(ctx, hostconfig.Config{
			AppChannel:     httpCh,
			CallbackStream: mgr,
		})
		require.ErrorIs(t, err, ErrCallbackStreamWithHTTPActors)

		// Once the HTTP actor types are unregistered, callback streaming is allowed again.
		require.NoError(t, a.UnRegisterHosted(ctx, "httpActor"))
		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor"},
			AppChannel:       httpCh,
			CallbackStream:   mgr,
		}))
	})
}
