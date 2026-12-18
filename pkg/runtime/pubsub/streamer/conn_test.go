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

package streamer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rtv1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	rtpubsub "github.com/dapr/dapr/pkg/runtime/pubsub"
)

func TestNotifyPublishResponse(t *testing.T) {
	newConn := func() *conn {
		return &conn{
			connectionID:     1,
			closeCh:          make(chan struct{}),
			publishResponses: make(PublishResponses),
			inFlight:         make(map[string]chan struct{}),
		}
	}
	resp := &rtv1pb.SubscribeTopicEventsRequestProcessedAlpha1{Id: "a"}

	t.Run("a duplicate response does not block", func(t *testing.T) {
		c := newConn()
		ch, cleanup, err := c.registerPublishResponse(t.Context(), "a")
		require.NoError(t, err)
		defer cleanup()

		done := make(chan struct{})
		go func() {
			c.notifyPublishResponse(resp)
			c.notifyPublishResponse(resp)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			require.Fail(t, "a second response for the same id blocked the receive loop")
		}
		assert.Equal(t, "a", (<-ch).GetId())
	})

	t.Run("cleanup leaves the channel open for a receive loop that still holds it", func(t *testing.T) {
		c := newConn()
		ch, cleanup, err := c.registerPublishResponse(t.Context(), "a")
		require.NoError(t, err)
		cleanup()
		assert.NotPanics(t, func() {
			select {
			case ch <- resp:
			default:
			}
		})
	})
}

func TestRegisterPublishResponse(t *testing.T) {
	newConn := func() *conn {
		return &conn{
			connectionID:     1,
			closeCh:          make(chan struct{}),
			publishResponses: make(PublishResponses),
			inFlight:         make(map[string]chan struct{}),
		}
	}
	resp := &rtv1pb.SubscribeTopicEventsRequestProcessedAlpha1{Id: "a"}

	t.Run("a second publish with the same id waits for the first to finish", func(t *testing.T) {
		c := newConn()
		ch1, cleanup1, err := c.registerPublishResponse(t.Context(), "a")
		require.NoError(t, err)

		type registered struct {
			ch      chan *rtv1pb.SubscribeTopicEventsRequestProcessedAlpha1
			cleanup func()
		}
		second := make(chan registered, 1)
		go func() {
			ch2, cleanup2, rerr := c.registerPublishResponse(t.Context(), "a")
			assert.NoError(t, rerr)
			second <- registered{ch2, cleanup2}
		}()

		select {
		case <-second:
			require.Fail(t, "a second publish for the same id registered while the first was pending")
		case <-time.After(100 * time.Millisecond):
		}

		// The response reaches the first publish, not the second.
		c.notifyPublishResponse(resp)
		assert.Equal(t, "a", (<-ch1).GetId())
		cleanup1()

		var r registered
		select {
		case r = <-second:
		case <-time.After(5 * time.Second):
			require.Fail(t, "the second publish did not register after the first finished")
		}
		defer r.cleanup()

		c.notifyPublishResponse(resp)
		assert.Equal(t, "a", (<-r.ch).GetId())
	})

	t.Run("waiting for an earlier publish stops with the context", func(t *testing.T) {
		c := newConn()
		_, cleanup, err := c.registerPublishResponse(t.Context(), "a")
		require.NoError(t, err)
		defer cleanup()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, _, err = c.registerPublishResponse(ctx, "a")
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("waiting for an earlier publish stops when the stream closes", func(t *testing.T) {
		c := newConn()
		_, cleanup, err := c.registerPublishResponse(t.Context(), "a")
		require.NoError(t, err)
		defer cleanup()

		close(c.closeCh)
		_, _, err = c.registerPublishResponse(t.Context(), "a")
		require.ErrorIs(t, err, rtpubsub.ErrSubscriptionClosed)
	})
}
