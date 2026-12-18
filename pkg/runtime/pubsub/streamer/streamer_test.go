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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	rtv1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	rtpubsub "github.com/dapr/dapr/pkg/runtime/pubsub"
)

type fakeStream struct {
	grpc.ServerStream
	ctx  context.Context
	sent chan *rtv1pb.SubscribeTopicEventsResponseAlpha1
	recv chan *rtv1pb.SubscribeTopicEventsRequestAlpha1
	// sendErr, when set, fails every Send.
	sendErr error
}

func (f *fakeStream) Context() context.Context { return f.ctx }

func (f *fakeStream) Send(resp *rtv1pb.SubscribeTopicEventsResponseAlpha1) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent <- resp
	return nil
}

func (f *fakeStream) Recv() (*rtv1pb.SubscribeTopicEventsRequestAlpha1, error) {
	select {
	case req := <-f.recv:
		return req, nil
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

// A message delivered on a different topic than the one subscribed to (a
// pattern, wildcard or shared subscription) reaches the stream, and the client
// sees the topic it arrived on.
func TestPublishDeliveredTopic(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	s := New(t.Context(), Options{}).(*streamer)
	stream := &fakeStream{
		ctx:  ctx,
		sent: make(chan *rtv1pb.SubscribeTopicEventsResponseAlpha1, 1),
		recv: make(chan *rtv1pb.SubscribeTopicEventsRequestAlpha1),
	}
	req := &rtv1pb.SubscribeTopicEventsRequestInitialAlpha1{PubsubName: "mypub", Topic: "orders-pattern"}

	subErr := make(chan error, 1)
	go func() {
		subErr <- s.Subscribe(stream, req, 1)
	}()

	require.Eventually(t, func() bool {
		s.lock.RLock()
		defer s.lock.RUnlock()
		_, ok := s.subscribers[s.StreamerKey("mypub", "orders-pattern")][1]
		return ok
	}, 5*time.Second, 10*time.Millisecond)

	pubErr := make(chan error, 1)
	go func() {
		_, err := s.Publish(ctx, &rtpubsub.SubscribedMessage{
			CloudEvent:        map[string]any{"id": "msg1"},
			Topic:             "orders-a",
			SubscriptionTopic: "orders-pattern",
			PubSub:            "mypub",
			SubscriberID:      1,
		})
		pubErr <- err
	}()

	select {
	case resp := <-stream.sent:
		assert.Equal(t, "orders-a", resp.GetEventMessage().GetTopic())
	case err := <-pubErr:
		require.Fail(t, "publish returned before the message was sent", "err: %v", err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for event message")
	}

	stream.recv <- &rtv1pb.SubscribeTopicEventsRequestAlpha1{
		SubscribeTopicEventsRequestType: &rtv1pb.SubscribeTopicEventsRequestAlpha1_EventProcessed{
			EventProcessed: &rtv1pb.SubscribeTopicEventsRequestProcessedAlpha1{
				Id:     "msg1",
				Status: &rtv1pb.TopicEventResponse{Status: rtv1pb.TopicEventResponse_SUCCESS},
			},
		},
	}

	select {
	case err := <-pubErr:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for publish response")
	}

	cancel()
	select {
	case <-subErr:
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for subscribe to return")
	}
}

func testMessage() *rtpubsub.SubscribedMessage {
	return &rtpubsub.SubscribedMessage{
		CloudEvent:        map[string]any{"id": "msg1"},
		Topic:             "a",
		SubscriptionTopic: "a",
		PubSub:            "mypub",
		SubscriberID:      1,
	}
}

// A stream that closes while a message is in flight, or is gone by the time a
// retry publishes, reports a closed subscription. The subscription then leaves
// the message for the broker to redeliver, instead of settling it as a
// failed delivery.
func TestPublishOnClosedStreamIsSubscriptionClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	s := New(t.Context(), Options{}).(*streamer)
	stream := &fakeStream{
		ctx:  ctx,
		sent: make(chan *rtv1pb.SubscribeTopicEventsResponseAlpha1, 1),
	}
	req := &rtv1pb.SubscribeTopicEventsRequestInitialAlpha1{PubsubName: "mypub", Topic: "a"}

	subErr := make(chan error, 1)
	go func() {
		subErr <- s.Subscribe(stream, req, 1)
	}()
	require.Eventually(t, func() bool {
		s.lock.RLock()
		defer s.lock.RUnlock()
		_, ok := s.subscribers[s.StreamerKey("mypub", "a")][1]
		return ok
	}, 5*time.Second, 10*time.Millisecond)

	pubErr := make(chan error, 1)
	go func() {
		_, err := s.Publish(t.Context(), testMessage())
		pubErr <- err
	}()
	select {
	case resp := <-stream.sent:
		require.Equal(t, "msg1", resp.GetEventMessage().GetId())
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for event message")
	}

	cancel()
	select {
	case err := <-pubErr:
		require.ErrorIs(t, err, rtpubsub.ErrSubscriptionClosed)
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for the in-flight publish")
	}
	select {
	case <-subErr:
	case <-time.After(5 * time.Second):
		require.Fail(t, "timed out waiting for Subscribe to return")
	}

	_, err := s.Publish(t.Context(), testMessage())
	require.ErrorIs(t, err, rtpubsub.ErrSubscriptionClosed)
}

// A send that fails because the stream closed is a closed subscription, so the
// subscription leaves the message for redelivery. Any other send failure stays
// retriable.
func TestPublishSendFailure(t *testing.T) {
	for _, closed := range []bool{true, false} {
		t.Run(fmt.Sprintf("stream closed %t", closed), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if closed {
				cancel()
			}

			s := New(t.Context(), Options{}).(*streamer)
			c := &conn{
				stream:           &fakeStream{ctx: ctx, sendErr: errors.New("transport is closing")},
				connectionID:     1,
				closeCh:          make(chan struct{}),
				publishResponses: make(PublishResponses),
			}
			s.subscribers[s.StreamerKey("mypub", "a")] = Connections{1: c}

			_, err := s.Publish(t.Context(), testMessage())
			require.Error(t, err)
			assert.Equal(t, closed, errors.Is(err, rtpubsub.ErrSubscriptionClosed))
		})
	}
}
