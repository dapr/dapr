/*
Copyright 2024 The Dapr Authors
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
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	contribpubsub "github.com/dapr/components-contrib/pubsub"
	"github.com/dapr/dapr/pkg/config"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	rtv1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	rterrors "github.com/dapr/dapr/pkg/runtime/errors"
	rtpubsub "github.com/dapr/dapr/pkg/runtime/pubsub"
	"github.com/dapr/kit/logger"
)

type Options struct {
	TracingSpec *config.TracingSpec
}

type Connections map[rtpubsub.ConnectionID]*conn

type Subscribers map[string]Connections

type ConnectionChannel map[rtpubsub.ConnectionID]chan *rtv1pb.SubscribeTopicEventsRequestProcessedAlpha1

type PublishResponses map[string]ConnectionChannel

type streamer struct {
	tracingSpec *config.TracingSpec
	subscribers Subscribers
	// subscribersByID indexes connections by the pubsub they belong to and
	// their connection ID. A component may deliver a message on a topic other
	// than the subscribed one (patterns, wildcards, shared subscriptions), so
	// the topic cannot be used to find the connection on that path.
	subscribersByID map[string]Connections

	lock    sync.RWMutex
	closeCh <-chan struct{}
}

var log = logger.NewLogger("dapr.runtime.pubsub.streamer")

// TODO: @joshvanl: remove context after refactor.
func New(ctx context.Context, opts Options) rtpubsub.AdapterStreamer {
	return &streamer{
		tracingSpec:     opts.TracingSpec,
		subscribers:     make(Subscribers),
		subscribersByID: make(map[string]Connections),
		closeCh:         ctx.Done(),
	}
}

func (s *streamer) Subscribe(stream rtv1pb.Dapr_SubscribeTopicEventsAlpha1Server, req *rtv1pb.SubscribeTopicEventsRequestInitialAlpha1, connectionID rtpubsub.ConnectionID, start func() error) error {
	key := s.StreamerKey(req.GetPubsubName(), req.GetTopic())

	connection := &conn{
		stream:           stream,
		connectionID:     connectionID,
		closeCh:          make(chan struct{}),
		ready:            make(chan struct{}),
		publishResponses: make(PublishResponses),
		inFlight:         make(map[string]chan struct{}),
	}

	s.lock.Lock()
	if s.subscribers[key] == nil {
		s.subscribers[key] = make(Connections)
	}

	s.subscribers[key][connectionID] = connection
	if s.subscribersByID == nil {
		s.subscribersByID = make(map[string]Connections)
	}
	if s.subscribersByID[req.GetPubsubName()] == nil {
		s.subscribersByID[req.GetPubsubName()] = make(Connections)
	}
	s.subscribersByID[req.GetPubsubName()][connectionID] = connection
	s.lock.Unlock()

	defer func() {
		s.lock.Lock()
		select {
		case <-connection.closeCh:
		default:
			close(connection.closeCh)
		}

		if connections, ok := s.subscribers[key]; ok {
			delete(connections, connectionID)

			if len(connections) == 0 {
				delete(s.subscribers, key)
			}
		}

		if connections, ok := s.subscribersByID[req.GetPubsubName()]; ok {
			delete(connections, connectionID)

			if len(connections) == 0 {
				delete(s.subscribersByID, req.GetPubsubName())
			}
		}
		s.lock.Unlock()
	}()

	// The connection is registered before the subscription starts, so a
	// message delivered as soon as it starts finds it, and waits in Publish
	// until the initial response is sent.
	if err := start(); err != nil {
		return err
	}
	connection.streamLock.Lock()
	err := stream.Send(&rtv1pb.SubscribeTopicEventsResponseAlpha1{
		SubscribeTopicEventsResponseType: &rtv1pb.SubscribeTopicEventsResponseAlpha1_InitialResponse{
			InitialResponse: new(rtv1pb.SubscribeTopicEventsResponseInitialAlpha1),
		},
	})
	connection.streamLock.Unlock()
	if err != nil {
		return err
	}
	close(connection.ready)

	log.Infof("Subscribing to pubsub '%s' topic '%s' ConnectionID %d", req.GetPubsubName(), req.GetTopic(), connectionID)

	// TODO: @joshvanl: remove after pubsub refactor.
	errCh := make(chan error, 2)

	go func() {
		select {
		case <-s.closeCh:
			connection.lock.Lock()
			connection.closed.Store(true)

			if len(connection.publishResponses) == 0 {
				errCh <- errors.New("stream closed")
			}
			connection.lock.Unlock()
		case <-connection.closeCh:
		case <-stream.Context().Done():
		}
	}()

	go func() {
		var err error

		select {
		case <-connection.closeCh:
			err = errors.New("stream closed")
		case <-stream.Context().Done():
			err = stream.Context().Err()
		}

		errCh <- err
	}()

	go func() {
		errCh <- s.recvLoop(stream, req, connection)
	}()

	return <-errCh
}

func (s *streamer) recvLoop(
	stream rtv1pb.Dapr_SubscribeTopicEventsAlpha1Server,
	req *rtv1pb.SubscribeTopicEventsRequestInitialAlpha1,
	conn *conn,
) error {
	for {
		resp, err := stream.Recv()

		stat, ok := status.FromError(err)

		if (ok && stat.Code() == codes.Canceled) ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, io.EOF) {
			log.Infof("Unsubscribed from pubsub '%s' topic '%s'", req.GetPubsubName(), req.GetTopic())
			return err
		}

		if err != nil {
			log.Errorf("Error receiving message from client stream: %s", err)
			return err
		}

		eventResp := resp.GetEventProcessed()
		if eventResp == nil {
			return errors.New("duplicate initial request received")
		}

		conn.notifyPublishResponse(eventResp)
	}
}

// TODO: @joshvanl: move diagnostics.
func (s *streamer) Publish(ctx context.Context, msg *rtpubsub.SubscribedMessage) (*rtv1pb.SubscribeTopicEventsRequestProcessedAlpha1, error) {
	// Look the stream up by the topic it subscribed with, not the topic the
	// message arrived on: they differ for pattern, wildcard and shared
	// subscriptions.
	s.lock.RLock()
	key := s.StreamerKey(msg.PubSub, msg.SubscriptionTopic)
	connection, ok := s.subscribers[key][msg.SubscriberID]
	if !ok {
		connection, ok = s.subscribersByID[msg.PubSub][msg.SubscriberID]
	}
	if !ok {
		// Fall back to scanning the subscriptions for the pubsub. The topic
		// in the message is the one the component delivered on, which may
		// differ from the subscribed topic.
		prefix := "___" + msg.PubSub + "||"
		for key, connections := range s.subscribers {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			if c, exists := connections[msg.SubscriberID]; exists {
				connection, ok = c, true
				break
			}
		}
	}
	s.lock.RUnlock()

	// A stream that is gone or closing is a closed subscription, not a failed
	// delivery: the subscription leaves the message for the broker to
	// redeliver instead of settling it.
	if !ok {
		return nil, fmt.Errorf("%w: no streamer subscribed to pubsub %q topic %q", rtpubsub.ErrSubscriptionClosed, msg.PubSub, msg.SubscriptionTopic)
	}

	if connection.closed.Load() {
		return nil, rtpubsub.ErrSubscriptionClosed
	}

	select {
	case <-connection.ready:
	case <-connection.closeCh:
		return nil, rtpubsub.ErrSubscriptionClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	ctx, envelope, span, err := rtpubsub.GRPCEnvelopeFromSubscriptionMessage(ctx, msg, log, s.tracingSpec)
	if err != nil {
		return nil, err
	}

	if span != nil {
		// Ending a span twice is a no-op, so the send path below still sets
		// the status first; this only keeps the span ended on the early
		// return.
		defer span.End()
	}

	ch, cleanup, err := connection.registerPublishResponse(ctx, envelope.GetId())
	if err != nil {
		return nil, err
	}
	defer cleanup()

	start := time.Now()

	connection.streamLock.Lock()
	err = connection.stream.Send(&rtv1pb.SubscribeTopicEventsResponseAlpha1{
		SubscribeTopicEventsResponseType: &rtv1pb.SubscribeTopicEventsResponseAlpha1_EventMessage{
			EventMessage: envelope,
		},
	})
	connection.streamLock.Unlock()

	elapsed := diag.ElapsedSince(start)

	if span != nil {
		m := diag.ConstructSubscriptionSpanAttributes(envelope.GetTopic())
		diag.AddAttributesToSpan(span, m)
		diag.UpdateSpanStatusFromGRPCError(span, err)
		span.End()
	}

	if err != nil {
		select {
		case <-connection.closeCh:
			return nil, rtpubsub.ErrSubscriptionClosed
		case <-connection.stream.Context().Done():
			return nil, rtpubsub.ErrSubscriptionClosed
		default:
		}
		err = fmt.Errorf("error returned from app while processing pub/sub event %v: %w", msg.CloudEvent[contribpubsub.IDField], rterrors.NewRetriable(err))
		log.Debug(err)
		diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, msg.PubSub, strings.ToLower(string(contribpubsub.Retry)), "", msg.Topic, elapsed)

		return nil, err
	}

	select {
	case resp := <-ch:
		return resp, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-connection.closeCh:
		err = rtpubsub.ErrSubscriptionClosed
	}
	// The client may have acked just before the stream closed.
	select {
	case resp := <-ch:
		return resp, nil
	default:
		return nil, err
	}
}

func (s *streamer) StreamerKey(pubsub, topic string) string {
	return "___" + pubsub + "||" + normalizeTopic(topic)
}

// normalizeTopic strips the MQTT shared-subscription prefix ($share/<group>/)
// from a topic. Components strip the prefix before delivering messages, so
// Publish sees the bare topic while Subscribe registers the prefixed one; both
// must build the same key.
func normalizeTopic(topic string) string {
	rest, ok := strings.CutPrefix(topic, "$share/")
	if !ok {
		return topic
	}
	group, stripped, ok := strings.Cut(rest, "/")
	if !ok || group == "" || stripped == "" {
		return topic
	}
	return stripped
}

func (s *streamer) Close(key string, connectionID rtpubsub.ConnectionID) {
	s.lock.Lock()
	defer s.lock.Unlock()

	conns, ok := s.subscribers[key]
	if ok {
		if conn, ok := conns[connectionID]; ok {
			close(conn.closeCh)
		}
	}
}
