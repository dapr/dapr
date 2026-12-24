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

package subscription

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v4"

	contribContenttype "github.com/dapr/components-contrib/contenttype"
	"github.com/dapr/components-contrib/metadata"
	contribpubsub "github.com/dapr/components-contrib/pubsub"
	"github.com/dapr/dapr/pkg/api/grpc/manager"
	pluggablepubsub "github.com/dapr/dapr/pkg/components/pubsub"
	"github.com/dapr/dapr/pkg/config"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	diagConsts "github.com/dapr/dapr/pkg/diagnostics/consts"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/resiliency/breaker"
	rterrors "github.com/dapr/dapr/pkg/runtime/errors"
	rtpubsub "github.com/dapr/dapr/pkg/runtime/pubsub"
	"github.com/dapr/dapr/pkg/runtime/subscription/postman"
	"github.com/dapr/kit/logger"
)

type Options struct {
	AppID           string
	Namespace       string
	PubSubName      string
	Topic           string
	PubSub          *rtpubsub.PubsubItem
	Resiliency      resiliency.Provider
	TraceSpec       *config.TracingSpec
	Route           rtpubsub.Subscription
	GRPC            *manager.Manager
	Adapter         rtpubsub.Adapter
	AdapterStreamer rtpubsub.AdapterStreamer
	ConnectionID    rtpubsub.ConnectionID
	Postman         postman.Interface
	// DeadLetterErrorDetailsEnabled is true when the
	// PubsubDeadLetterErrorDetails preview feature is enabled.
	DeadLetterErrorDetailsEnabled bool
}

type Subscription struct {
	appID        string
	namespace    string
	pubsubName   string
	topic        string
	pubsub       *rtpubsub.PubsubItem
	resiliency   resiliency.Provider
	route        rtpubsub.Subscription
	tracingSpec  *config.TracingSpec
	grpc         *manager.Manager
	connectionID rtpubsub.ConnectionID

	adapterStreamer rtpubsub.AdapterStreamer
	adapter         rtpubsub.Adapter

	cancel      func(cause error)
	drainSealed atomic.Bool
	closed      atomic.Bool
	inflight    atomic.Int64

	postman postman.Interface

	deadLetterErrorDetails rtpubsub.DeadLetterErrorDetailsConfig
}

var log = logger.NewLogger("dapr.runtime.processor.subscription")

// drainMaxDuration caps how long Stop will wait for the drain to settle.
// var rather than const so tests can shorten it.
var drainMaxDuration = 30 * time.Second

// deadLetterPublishTimeout caps the publish to the dead-letter topic when the
// inbound message context has already been consumed by the resiliency policy's
// retry budget. Picked to be generous enough to cover a healthy broker
// round-trip plus the component's internal publish retries, but short enough
// that a wedged broker does not block the inbound subscriber loop
// indefinitely.
const deadLetterPublishTimeout = 30 * time.Second

const (
	BinaryCloudEventHeaderPrefix = "ce_"
	DefaultCloudEventContentType = "application/json"
	ContentTypeMetadataKey       = "content-type"
)

func New(opts Options) (*Subscription, error) {
	allowed := rtpubsub.IsSubscriptionAllowed(opts.Topic, opts.Route.Metadata, opts.PubSub)
	if !allowed {
		return nil, fmt.Errorf("subscription to topic '%s' on pubsub '%s' is not allowed", opts.Topic, opts.PubSubName)
	}

	ctx, cancel := context.WithCancelCause(context.Background())

	s := &Subscription{
		appID:           opts.AppID,
		namespace:       opts.Namespace,
		pubsubName:      opts.PubSubName,
		topic:           opts.Topic,
		pubsub:          opts.PubSub,
		resiliency:      opts.Resiliency,
		route:           opts.Route,
		tracingSpec:     opts.TraceSpec,
		grpc:            opts.GRPC,
		cancel:          cancel,
		adapter:         opts.Adapter,
		connectionID:    opts.ConnectionID,
		adapterStreamer: opts.AdapterStreamer,
		postman:         opts.Postman,
		deadLetterErrorDetails: rtpubsub.DeadLetterErrorDetailsConfigFromMetadata(
			opts.Route.Metadata, opts.DeadLetterErrorDetailsEnabled, opts.PubSubName, opts.Topic,
		),
	}

	name := s.pubsubName
	route := s.route
	policyDef := s.resiliency.ComponentInboundPolicy(name, resiliency.Pubsub)
	routeMetadata := route.Metadata

	namespaced := s.pubsub.NamespaceScoped

	if route.BulkSubscribe != nil && route.BulkSubscribe.Enabled {
		err := s.bulkSubscribeTopic(ctx, policyDef)
		if err != nil {
			cancel(nil)
			return nil, fmt.Errorf("failed to bulk subscribe to topic %s: %w", s.topic, err)
		}

		return s, nil
	}

	subscribeTopic := s.topic
	if namespaced {
		subscribeTopic = s.namespace + s.topic
	}

	// Subscribe establishes the consumer connection directly (it does not run
	// through a policy Runner), so attach the workload's SPIFFE identity to its
	// context here just as the Runner does for other component operations.
	err := s.pubsub.Component.Subscribe(policyDef.ComponentContext(ctx), contribpubsub.SubscribeRequest{
		Topic:    subscribeTopic,
		Metadata: routeMetadata,
	}, func(ctx context.Context, msg *contribpubsub.NewMessage) error {
		// drainSealed bars new work after Stop has sealed the drain.
		if s.drainSealed.Load() {
			<-ctx.Done()
			return ctx.Err()
		}
		s.addInFlight(ctx, 1)

		// closed signals shutdown is in progress; block on ctx.Done
		// rather than returning an error (which would cause the broker
		// to NACK the message and route it to a dead-letter queue
		// instead of redelivering on rebalance). Decrement before
		// blocking so Stop's inflight wait can proceed.
		if s.closed.Load() {
			s.addInFlight(ctx, -1)
			<-ctx.Done()
			return ctx.Err()
		}

		released := false
		defer func() {
			if !released {
				s.addInFlight(ctx, -1)
			}
		}()

		if msg.Metadata == nil {
			msg.Metadata = make(map[string]string, 1)
		}

		if msg.ContentType != nil {
			msg.Metadata[ContentTypeMetadataKey] = *msg.ContentType
		}

		contentType, ok := msg.Metadata[ContentTypeMetadataKey]

		if !ok {
			contentType = DefaultCloudEventContentType
		}

		msg.Metadata[rtpubsub.MetadataKeyPubSub] = name

		msgTopic := msg.Topic
		if s.pubsub.NamespaceScoped {
			msgTopic = strings.Replace(msgTopic, s.namespace, "", 1)
		}

		if !rtpubsub.IsDeliveryAllowed(s.topic, msgTopic, s.pubsub) {
			log.Debugf("dropping message from protected topic %s received by subscription to topic %s on pubsub %s", msgTopic, s.topic, name)
			diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Drop)), "", msgTopic, 0)
			return nil
		}

		rawPayload, err := metadata.IsRawPayload(route.Metadata)
		if err != nil {
			log.Errorf("error deserializing pubsub metadata: %s", err)

			if route.DeadLetterTopic != "" {
				dlqErr := s.sendToDeadLetter(ctx, name, msg, route.DeadLetterTopic, "")
				if dlqErr == nil {
					// dlq has been configured and message is successfully sent to dlq.
					diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Drop)), "", msgTopic, 0)
					return nil
				}
			}

			diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Retry)), "", msgTopic, 0)

			return err
		}

		var cloudEvent map[string]any

		data := msg.Data

		switch {
		case rawPayload:
			cloudEvent = contribpubsub.FromRawPayload(msg.Data, msgTopic, name)
			if traceid, ok := msg.Metadata[contribpubsub.TraceIDField]; ok {
				cloudEvent[contribpubsub.TraceIDField] = traceid
			}

			if traceparent, ok := msg.Metadata[contribpubsub.TraceParentField]; ok {
				cloudEvent[contribpubsub.TraceParentField] = traceparent
				// traceparent supersedes traceid
				cloudEvent[contribpubsub.TraceIDField] = traceparent
			}

			if tracestate, ok := msg.Metadata[contribpubsub.TraceStateField]; ok {
				cloudEvent[contribpubsub.TraceStateField] = tracestate
			}

			if baggage, ok := msg.Metadata[diagConsts.BaggageHeader]; ok {
				cloudEvent[diagConsts.BaggageHeader] = baggage
			}

			data, err = json.Marshal(cloudEvent)
			if err != nil {
				log.Errorf("error serializing cloud event in pubsub %s and topic %s: %s", name, msgTopic, err)

				if route.DeadLetterTopic != "" {
					dlqErr := s.sendToDeadLetter(ctx, name, msg, route.DeadLetterTopic, "")
					if dlqErr == nil {
						// dlq has been configured and message is successfully sent to dlq.
						diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Drop)), "", msgTopic, 0)
						return nil
					}
				}

				diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Retry)), "", msgTopic, 0)

				return err
			}
		case contribContenttype.IsBinaryContentType(contentType):
			cloudEvent = make(map[string]any)
			// Reconstruct CloudEvent from metadata
			for k, v := range msg.Metadata {
				if after, ok0 := strings.CutPrefix(strings.ToLower(k), BinaryCloudEventHeaderPrefix); ok0 {
					ceKey := after
					cloudEvent[ceKey] = v
				}
			}

			cloudEvent[contribpubsub.DataField] = msg.Data
			cloudEvent[contribpubsub.DataContentTypeField] = contentType
		default:
			// all messages consumed with "rawPayload=false" are deserialized as a CloudEvent
			err = json.Unmarshal(msg.Data, &cloudEvent)
			if err != nil {
				log.Errorf("error deserializing cloud event in pubsub %s and topic %s: %s", name, msgTopic, err)

				if route.DeadLetterTopic != "" {
					dlqErr := s.sendToDeadLetter(ctx, name, msg, route.DeadLetterTopic, "")
					if dlqErr == nil {
						// dlq has been configured and message is successfully sent to dlq.
						diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Drop)), "", msgTopic, 0)
						return nil
					}
				}

				diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Retry)), "", msgTopic, 0)

				return err
			}

			// A JSON `null` body (e.g. a Kafka tombstone) decodes without
			// error into a nil map; allocate one so the tracing fallback
			// below can write into it.
			if cloudEvent == nil {
				cloudEvent = make(map[string]any)
			}

			// fallback to message metadata to propagate the tracing information
			if _, ok := cloudEvent[contribpubsub.TraceIDField]; !ok {
				if traceid, ok := msg.Metadata[contribpubsub.TraceIDField]; ok {
					cloudEvent[contribpubsub.TraceIDField] = traceid
				}
			}

			if _, ok := cloudEvent[contribpubsub.TraceParentField]; !ok {
				if traceparent, ok := msg.Metadata[contribpubsub.TraceParentField]; ok {
					cloudEvent[contribpubsub.TraceParentField] = traceparent
					// traceparent supersedes traceid
					cloudEvent[contribpubsub.TraceIDField] = traceparent
				}
			}

			if _, ok := cloudEvent[contribpubsub.TraceStateField]; !ok {
				if tracestate, ok := msg.Metadata[contribpubsub.TraceStateField]; ok {
					cloudEvent[contribpubsub.TraceStateField] = tracestate
				}
			}

			if _, ok := cloudEvent[diagConsts.BaggageHeader]; !ok {
				if baggage, ok := msg.Metadata[diagConsts.BaggageHeader]; ok {
					cloudEvent[diagConsts.BaggageHeader] = baggage
				}
			}
		}

		if contribpubsub.HasExpired(cloudEvent) {
			log.Warnf("dropping expired pub/sub event %v as of %v", cloudEvent[contribpubsub.IDField], cloudEvent[contribpubsub.ExpirationField])
			diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Drop)), "", msgTopic, 0)

			if route.DeadLetterTopic != "" {
				_ = s.sendToDeadLetter(ctx, name, msg, route.DeadLetterTopic, "")
			}

			return nil
		}

		routePath, shouldProcess, err := findMatchingRoute(route.Rules, cloudEvent)
		if err != nil {
			log.Errorf("error finding matching route for event %v in pubsub %s and topic %s: %s", cloudEvent[contribpubsub.IDField], name, msgTopic, err)

			if route.DeadLetterTopic != "" {
				dlqErr := s.sendToDeadLetter(ctx, name, msg, route.DeadLetterTopic, "")
				if dlqErr == nil {
					// dlq has been configured and message is successfully sent to dlq.
					diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Drop)), "", msgTopic, 0)
					return nil
				}
			}

			diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Retry)), "", msgTopic, 0)

			return err
		}

		if !shouldProcess {
			// The event does not match any route specified so ignore it.
			log.Debugf("no matching route for event %v in pubsub %s and topic %s; skipping", cloudEvent[contribpubsub.IDField], name, msgTopic)
			diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Drop)), strings.ToLower(string(contribpubsub.Success)), msgTopic, 0)

			if route.DeadLetterTopic != "" {
				_ = s.sendToDeadLetter(ctx, name, msg, route.DeadLetterTopic, "")
			}

			return nil
		}

		sm := &rtpubsub.SubscribedMessage{
			CloudEvent:        cloudEvent,
			Data:              data,
			Topic:             msgTopic,
			SubscriptionTopic: s.topic,
			Metadata:          msg.Metadata,
			Path:              routePath,
			PubSub:            name,
			SubscriberID:      s.connectionID,
		}
		// Preserve the last app-provided details across resiliency attempts.
		// The final error can be a circuit-breaker open or timeout with no
		// details even though an earlier attempt returned a message. Guarded
		// with a mutex because resiliency's timeout wrapper can return before
		// a timed-out attempt goroutine finishes.
		var (
			lastErrorDetailsMu sync.Mutex
			lastErrorDetails   string
		)
		policyRunner := resiliency.NewRunner[any](ctx, policyDef)
		_, err = policyRunner(func(ctx context.Context) (any, error) {
			pErr := s.postman.Deliver(ctx, sm)
			// Details are only read when a dead-letter publish can use them.
			if s.deadLetterErrorDetails.Enabled && route.DeadLetterTopic != "" {
				if d := rtpubsub.ErrorDetails(pErr); d != "" {
					lastErrorDetailsMu.Lock()
					lastErrorDetails = d
					lastErrorDetailsMu.Unlock()
				}
			}

			if errors.Is(pErr, rtpubsub.ErrSubscriptionClosed) {
				// Retrying cannot reach a closed stream, and a later attempt,
				// such as one an open circuit breaker rejects, would replace
				// the closure that leaves the message for redelivery.
				return nil, backoff.Permanent(pErr)
			}

			var rErr *rterrors.RetriableError
			if errors.As(pErr, &rErr) {
				log.Warnf("encountered a retriable error while publishing a subscribed message to topic %s, err: %v", msgTopic, rErr.Unwrap())
			} else if errors.Is(pErr, rtpubsub.ErrMessageDropped) {
				// send dropped message to dead letter queue if configured
				if route.DeadLetterTopic != "" {
					derr := s.sendToDeadLetter(ctx, name, msg, route.DeadLetterTopic, rtpubsub.ErrorDetails(pErr))
					if derr != nil {
						log.Warnf("failed to send dropped message to dead letter queue for topic %s: %v", msgTopic, derr)
						return nil, pErr
					}
				}

				return nil, nil
			} else if pErr != nil {
				log.Errorf("encountered a non-retriable error while publishing a subscribed message to topic %s, err: %v", msgTopic, pErr)
			}

			return nil, pErr
		})
		// When the subscription is closing (e.g. during shutdown or
		// hot-reload), block on the handler context rather than returning
		// an error. Returning an error causes the broker to NACK the
		// message (e.g. routing it to a dead-letter queue), which is
		// incorrect during graceful shutdown. Decrement inflight before
		// blocking so Stop's wait can proceed.
		if err != nil && (s.closed.Load() || errors.Is(err, rtpubsub.ErrSubscriptionClosed)) {
			released = true
			s.addInFlight(ctx, -1)
			<-ctx.Done()
			return ctx.Err()
		}

		// when runtime shutting down, don't send to DLQ
		if err != nil && err != context.Canceled {
			// Sending msg to dead letter queue.
			// If no DLQ is configured, return error for backwards compatibility (component-level retry).
			if route.DeadLetterTopic != "" {
				details := rtpubsub.ErrorDetails(err)
				if details == "" {
					lastErrorDetailsMu.Lock()
					details = lastErrorDetails
					lastErrorDetailsMu.Unlock()
				}
				dlqErr := s.sendToDeadLetter(ctx, name, msg, route.DeadLetterTopic, details)
				if dlqErr == nil {
					// dlq has been configured and message is successfully sent to dlq.
					diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Drop)), "", msgTopic, 0)
					return nil
				}
			}

			diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, name, strings.ToLower(string(contribpubsub.Retry)), "", msgTopic, 0)

			// A bounded retry policy that has run out, with no dead letter
			// topic to divert the message to, is a decision to stop trying.
			// Tell the component so it can record the message as handled
			// rather than redelivering it on the next reconnect, where it
			// would only exhaust the same budget again. Components that
			// cannot act on the sentinel are unaffected: it wraps the error
			// they already received.
			//
			// Everything below has to hold, because a component acting on the
			// sentinel stops redelivering the message for good:
			//
			//   - the policy can run out on its own. Without one configured
			//     the delivery made a single attempt, and a retriable failure
			//     still means retry.
			//   - the handler context is still live. A context cancelled by a
			//     rebalance or shutdown, or a component handler timeout such
			//     as Azure Service Bus's handlerTimeoutInSec, interrupted the
			//     delivery rather than exhausting it, and the message has to
			//     go back. A per-attempt timeout from the policy does not
			//     cancel this context, so retries that time out their way
			//     through the budget still qualify.
			//   - the retry condition did not exclude the error. A status the
			//     policy's `matching` rules leave out stops the loop after one
			//     attempt, which is not a budget running out.
			//   - the circuit breaker was closed. An open breaker rejected the
			//     message before the application ever saw it.
			if route.DeadLetterTopic == "" &&
				policyDef != nil &&
				policyDef.HasBoundedRetries() &&
				ctx.Err() == nil &&
				!policyDef.RetryExcluded(err) &&
				!breaker.IsErrorPermanent(err) {
				return fmt.Errorf("%w: %w", contribpubsub.ErrRetriesExhausted, err)
			}

			return err
		}

		return err
	})
	if err != nil {
		cancel(nil)
		return nil, fmt.Errorf("failed to subscribe to topic %s: %w", s.topic, err)
	}

	return s, nil
}

// addInFlight moves this subscription's drain counter and the shared gauge by
// the same delta. The counter is local because the drain is this
// subscription's alone; the gauge is shared, because other subscriptions can
// be publishing under the same labels.
func (s *Subscription) addInFlight(ctx context.Context, delta int64) {
	s.inflight.Add(delta)
	diag.DefaultComponentMonitoring.PubsubIngressInFlight(ctx, s.pubsubName, s.topic, delta)
}

func (s *Subscription) Stop(err ...error) {
	cause := errors.Join(err...)
	graceful := errors.Is(cause, contribpubsub.ErrGracefulShutdown)

	// Pause-and-drain on graceful shutdown: keep the broker session
	// alive so messages already buffered locally still flow to the app.
	// s.cancel at the end performs the actual close.
	paused := false
	if graceful {
		if pausable, ok := s.pubsub.Component.(contribpubsub.PausableSubscriber); ok {
			log.Infof("pausing subscription on topic %s during graceful shutdown", s.topic)
			// Bound Pause so a hung component cannot block shutdown forever.
			pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 5*time.Second)
			perr := pausable.Pause(pauseCtx)
			pauseCancel()
			switch {
			case perr == nil:
				paused = true
			case errors.Is(perr, pluggablepubsub.ErrPausableUnimplemented):
				// Legacy pluggable; fall back to close-first silently.
			default:
				log.Warnf("failed to pause subscription on topic %s during graceful shutdown: %v", s.topic, perr)
			}
		}
	}

	// On the close-first path closed is set up front so new handlers
	// self-eject; on the paused path closed stays false during drain.
	if !paused {
		s.closed.Store(true)
	}

	// Snapshot inflight; promoted to true if work is observed during drain
	// so the 400ms ack-settle below still fires.
	inflight := s.inflight.Load() > 0

	// Atomic polling rather than wg.Wait — contrib retry loops can
	// bracket the handler with Add/Done around backoffs and race Wait.
	// Single shared deadline across the paused drain + post-seal wait so
	// total Stop time is bounded by drainMaxDuration, not 2x.
	deadline := time.Now().Add(drainMaxDuration)
	hitCeiling := false
	if paused {
		drainPollInterval := 20 * time.Millisecond
		requiredStable := 5 // 100ms of stable quiet
		stable := 0
		for {
			if s.inflight.Load() > 0 {
				inflight = true
				stable = 0
			} else {
				stable++
				if stable >= requiredStable {
					break
				}
			}
			if time.Now().After(deadline) {
				log.Warnf("drain exceeded %s; sealing with inflight=%d on topic %s",
					drainMaxDuration, s.inflight.Load(), s.topic)
				hitCeiling = true
				break
			}
			time.Sleep(drainPollInterval)
		}
	}

	// Seal: bar new work and signal shutdown to in-flight handlers.
	s.drainSealed.Store(true)
	s.closed.Store(true)

	// On ceiling hit, force-cancel so stuck handlers' HTTP/gRPC calls
	// error out via ctx propagation. Join with the original cause so
	// downstream cause-based checks still see the graceful-shutdown
	// signal alongside the ceiling-exceeded reason.
	if hitCeiling {
		s.cancel(errors.Join(cause, errors.New("subscription drain ceiling exceeded")))
	}

	// Catch any handler that snuck in between drainSealed.Load and
	// inflight.Add — those resolve in microseconds via ctx propagation.
	// Reuses the same deadline; if the drain loop already burned it,
	// this exits immediately.
	for s.inflight.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	if s.adapterStreamer != nil {
		s.adapterStreamer.Close(s.adapterStreamer.StreamerKey(s.pubsubName, s.topic), s.connectionID)
	}
	// If there were in-flight requests then wait some time for the result to be
	// sent to the broker. This is because the message result context is
	// disparate. Skipped on ceiling hit: handlers were force-canceled above
	// and won't be acking, so the wait is wasted shutdown time.
	if inflight && !hitCeiling {
		time.Sleep(time.Millisecond * 400)
	}

	if len(err) > 0 {
		s.cancel(cause)
		return
	}

	s.cancel(nil)
}

func (s *Subscription) sendToDeadLetter(ctx context.Context, name string, msg *contribpubsub.NewMessage, deadLetterTopic string, errorDetails string) error {
	req := &contribpubsub.PublishRequest{
		Data:        msg.Data,
		PubsubName:  name,
		Topic:       deadLetterTopic,
		Metadata:    msg.Metadata,
		ContentType: msg.ContentType,
	}

	// The content type is copied into metadata when the message arrives, so
	// it is also set when the broker reported it only as a header.
	binaryCE := !s.deadLetterErrorDetails.RawPayload &&
		contribContenttype.IsBinaryContentType(msg.Metadata[ContentTypeMetadataKey])

	// If the parent context was explicitly canceled (e.g. shutdown), skip
	// the DLQ publish: detaching the deadline below would otherwise let this
	// block for up to deadLetterPublishTimeout while the runtime is trying
	// to shut down. Only a deadline-exhausted parent should be detached.
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}

	// Detach from the parent context's deadline before publishing. The
	// inbound message handler ctx is bounded by component-level handler timeouts
	// (e.g. handlerTimeoutInSec on Azure Service Bus) and may have been fully
	// consumed by an inbound resiliency policy's retry budget by the time we
	// reach this path. Publishing on that ctx then fails immediately with
	// "context deadline exceeded" without ever reaching the broker, the message
	// is NACK'd back to the broker, redelivered, retried again, DLQ fails again,
	// and the message never escapes the loop. The timeout below caps the
	// detached publish so it cannot block indefinitely.
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deadLetterPublishTimeout)
	defer cancel()
	err := rtpubsub.PublishDeadLetter(pubCtx, req, errorDetails, s.deadLetterErrorDetails, binaryCE,
		func(ctx context.Context, r *contribpubsub.PublishRequest) error {
			return s.adapter.Publish(ctx, r, rtpubsub.TransportModeGRPC)
		})
	if err != nil {
		log.Errorf("error sending message to dead letter, origin topic: %s dead letter topic %s err: %v", msg.Topic, deadLetterTopic, err)
		return err
	}

	return nil
}

// findMatchingRoute selects the path based on routing rules. If there are
// no matching rules, the route-level path is used.
func findMatchingRoute(rules []*rtpubsub.Rule, cloudEvent any) (path string, shouldProcess bool, err error) {
	hasRules := len(rules) > 0
	if hasRules {
		data := map[string]any{
			"event": cloudEvent,
		}

		rule, err := matchRoutingRule(rules, data)
		if err != nil {
			return "", false, err
		}

		if rule != nil {
			return rule.Path, true, nil
		}
	}

	return "", false, nil
}

func matchRoutingRule(rules []*rtpubsub.Rule, data map[string]any) (*rtpubsub.Rule, error) {
	for _, rule := range rules {
		if rule.Match == nil || len(rule.Match.String()) == 0 {
			return rule, nil
		}

		iResult, err := rule.Match.Eval(data)
		if err != nil {
			return nil, err
		}

		result, ok := iResult.(bool)
		if !ok {
			return nil, fmt.Errorf("the result of match expression %s was not a boolean", rule.Match)
		}

		if result {
			return rule, nil
		}
	}

	return nil, nil
}
