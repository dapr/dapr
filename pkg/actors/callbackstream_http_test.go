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
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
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

	t.Run("rejects HTTP registration while callback stream is active", func(t *testing.T) {
		t.Parallel()
		a := newTestActorsForCallbackStream(t)

		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"streamActor"},
			AppChannel:       httpCh,
			CallbackStream:   mgr,
		}))

		err := a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"httpActor"},
			AppChannel:       httpCh,
		})
		require.ErrorIs(t, err, ErrCallbackStreamWithHTTPActors)

		// After the stream unregisters its actor types, HTTP registration succeeds.
		require.NoError(t, a.UnRegisterHosted(ctx, "streamActor"))
		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"httpActor"},
			AppChannel:       httpCh,
		}))
	})

	t.Run("closing older stream preserves newer stream registration", func(t *testing.T) {
		t.Parallel()
		a := newTestActorsForCallbackStream(t)

		// Stream A and Stream B both register "sharedActor".
		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"sharedActor"},
			AppChannel:       httpCh,
			CallbackStream:   mgr,
		}))
		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"sharedActor"},
			AppChannel:       httpCh,
			CallbackStream:   mgr,
		}))

		// Stream A disconnects: "sharedActor" stays registered for Stream B
		// and registration readiness remains closed.
		require.NoError(t, a.UnRegisterHosted(ctx, "sharedActor"))
		assert.Contains(t, a.table.Registered(), "sharedActor")
		require.NoError(t, a.WaitForRegisteredHosts(ctx))
		err := a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"httpActor"},
			AppChannel:       httpCh,
		})
		require.ErrorIs(t, err, ErrCallbackStreamWithHTTPActors)

		// Stream B disconnects: "sharedActor" is unregistered and HTTP can register again.
		require.NoError(t, a.UnRegisterHosted(ctx, "sharedActor"))
		assert.NotContains(t, a.table.Registered(), "sharedActor")
		require.NoError(t, a.RegisterHosted(ctx, hostconfig.Config{
			HostedActorTypes: []string{"httpActor"},
			AppChannel:       httpCh,
		}))
	})

	t.Run("concurrent HTTP and stream registrations allow only one mode", func(t *testing.T) {
		t.Parallel()
		for range 25 {
			a := newTestActorsForCallbackStream(t)
			start := make(chan struct{})
			var wg sync.WaitGroup
			var httpErr, streamErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				httpErr = a.RegisterHosted(ctx, hostconfig.Config{
					HostedActorTypes: []string{"actorX"},
					AppChannel:       httpCh,
				})
			}()
			go func() {
				defer wg.Done()
				<-start
				streamErr = a.RegisterHosted(ctx, hostconfig.Config{
					HostedActorTypes: []string{"actorX"},
					AppChannel:       httpCh,
					CallbackStream:   mgr,
				})
			}()
			close(start)
			wg.Wait()
			assert.True(t, (httpErr == nil) != (streamErr == nil),
				"expected exactly one registration to succeed, got httpErr=%v streamErr=%v", httpErr, streamErr)
		}
	})
}
