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
	"google.golang.org/grpc"

	rtv1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	rtpubsub "github.com/dapr/dapr/pkg/runtime/pubsub"
)

type fakeStream struct {
	grpc.ServerStream
	ctx  context.Context
	sent chan *rtv1pb.SubscribeTopicEventsResponseAlpha1
	recv chan *rtv1pb.SubscribeTopicEventsRequestAlpha1
}

func (f *fakeStream) Context() context.Context { return f.ctx }

func (f *fakeStream) Send(resp *rtv1pb.SubscribeTopicEventsResponseAlpha1) error {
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
