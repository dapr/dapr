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
	actorstate "github.com/dapr/dapr/pkg/actors/state"
	tablefake "github.com/dapr/dapr/pkg/actors/table/fake"
	httpchannel "github.com/dapr/dapr/pkg/channel/http"
)

func newTestActorsForCallbackStream(t *testing.T) *actors {
	t.Helper()
	readyCh := make(chan struct{})
	close(readyCh)
	return &actors{
		disabled:       new(atomic.Pointer[error]),
		readyCh:        readyCh,
		closedCh:       make(chan struct{}),
		registerDoneCh: make(chan struct{}),
		table:          tablefake.New(),
		placement:      placementfake.New(),
		stateResolver:  actorstate.NewResolver(actorstate.ResolverOptions{}),
	}
}

func TestRegisterHostedCallbackStreamWithHTTPAppChannel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	httpChan := &httpchannel.Channel{}

	t.Run("allows callback stream when no HTTP actors are hosted", func(t *testing.T) {
		t.Parallel()
		a := newTestActorsForCallbackStream(t)
		mgr := callbackstream.NewManager()

		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor"},
			AppChannel:       httpChan,
			CallbackStream:   mgr,
		}))

		// A second stream registration for another actor type also succeeds.
		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor2"},
			AppChannel:       httpChan,
			CallbackStream:   mgr,
		}))
	})

	t.Run("rejects callback stream when HTTP actors are hosted and re-allows after unregister", func(t *testing.T) {
		t.Parallel()
		a := newTestActorsForCallbackStream(t)
		mgr := callbackstream.NewManager()

		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"httpActor"},
			AppChannel:       httpChan,
		}))

		err := a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor"},
			AppChannel:       httpChan,
			CallbackStream:   mgr,
		})
		require.ErrorIs(t, err, ErrCallbackStreamWithHTTPActors)

		// Even an empty stream registration is rejected while HTTP actors are hosted.
		err = a.RegisterHosted(ctx, hostconfig.Config{
			AppChannel:     httpChan,
			CallbackStream: mgr,
		})
		require.ErrorIs(t, err, ErrCallbackStreamWithHTTPActors)

		require.NoError(t, a.UnRegisterHosted(ctx, "httpActor"))

		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor"},
			AppChannel:       httpChan,
			CallbackStream:   mgr,
		}))
	})

	t.Run("rejects HTTP actor registration while callback stream is active", func(t *testing.T) {
		t.Parallel()
		a := newTestActorsForCallbackStream(t)
		mgr := callbackstream.NewManager()

		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor"},
			AppChannel:       httpChan,
			CallbackStream:   mgr,
		}))

		err := a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"httpActor"},
			AppChannel:       httpChan,
		})
		require.ErrorIs(t, err, ErrCallbackStreamWithHTTPActors)

		require.NoError(t, a.UnRegisterHosted(ctx, "streamActor"))

		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"httpActor"},
			AppChannel:       httpChan,
		}))
	})
}
