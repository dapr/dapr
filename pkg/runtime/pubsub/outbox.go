/*
Copyright 2023 The Dapr Authors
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

package pubsub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/google/uuid"

	"github.com/dapr/components-contrib/metadata"
	contribPubsub "github.com/dapr/components-contrib/pubsub"
	"github.com/dapr/components-contrib/state"
	"github.com/dapr/dapr/pkg/apis/components/v1alpha1"
	"github.com/dapr/dapr/pkg/outbox"
	"github.com/dapr/kit/logger"
	kitstrings "github.com/dapr/kit/strings"
)

const (
	outboxPublishPubsubKey           = "outboxPublishPubsub"
	outboxPublishTopicKey            = "outboxPublishTopic"
	outboxPubsubKey                  = "outboxPubsub"
	outboxDiscardWhenMissingStateKey = "outboxDiscardWhenMissingState"
	outboxStatePrefix                = "outbox"
	defaultStateScanDelay            = time.Second * 1
)

var outboxLogger = logger.NewLogger("dapr.outbox")

// errOutboxStateNotFound means the state store answered and the outbox state
// is not there. Only this error lets outboxDiscardWhenMissingState discard a
// message; a store that cannot be read says nothing about the state.
var errOutboxStateNotFound = errors.New("outbox state not found")

type outboxConfig struct {
	publishPubSub                 string
	publishTopic                  string
	outboxPubsub                  string
	outboxDiscardWhenMissingState bool
}

type outboxImpl struct {
	cloudEventExtractorFn func(map[string]any, string) string
	getPubsubFn           func(string) (contribPubsub.PubSub, bool)
	getStateFn            func(string) (state.Store, bool)
	publisher             Adapter
	outboxStores          map[string]outboxConfig
	lock                  sync.RWMutex
	namespace             string

	// componentCtxFn decorates the context used for the internal outbox
	// subscription and its state operations. Dapr wires this to attach the
	// workload's SPIFFE identity so the pubsub and state components can
	// authenticate to their backing infrastructure service.
	componentCtxFn func(context.Context) context.Context
}

type OptionsOutbox struct {
	Publisher             Adapter
	GetPubsubFn           func(string) (contribPubsub.PubSub, bool)
	GetStateFn            func(string) (state.Store, bool)
	CloudEventExtractorFn func(map[string]any, string) string
	Namespace             string
	ComponentContextFn    func(context.Context) context.Context
}

// NewOutbox returns an instance of an Outbox.
func NewOutbox(opts OptionsOutbox) outbox.Outbox {
	return &outboxImpl{
		cloudEventExtractorFn: opts.CloudEventExtractorFn,
		getPubsubFn:           opts.GetPubsubFn,
		getStateFn:            opts.GetStateFn,
		publisher:             opts.Publisher,
		outboxStores:          make(map[string]outboxConfig),
		namespace:             opts.Namespace,
		componentCtxFn:        opts.ComponentContextFn,
	}
}

// componentContext decorates ctx with the workload's SPIFFE identity for
// component operations. It is a no-op when no decorator is configured.
func (o *outboxImpl) componentContext(ctx context.Context) context.Context {
	if o.componentCtxFn == nil {
		return ctx
	}
	return o.componentCtxFn(ctx)
}

// AddOrUpdateOutbox examines a statestore for outbox properties and saves it for later usage in outbox operations.
func (o *outboxImpl) AddOrUpdateOutbox(stateStore v1alpha1.Component) {
	var (
		publishPubSub, publishTopicKey, outboxPubsub string
		outboxDiscardWhenMissingState                bool
	)

	for _, v := range stateStore.Spec.Metadata {
		switch v.Name {
		case outboxPublishPubsubKey:
			publishPubSub = v.Value.String()
		case outboxPublishTopicKey:
			publishTopicKey = v.Value.String()
		case outboxPubsubKey:
			outboxPubsub = v.Value.String()
		case outboxDiscardWhenMissingStateKey:
			outboxDiscardWhenMissingState = kitstrings.IsTruthy(v.Value.String())
		}
	}

	if publishPubSub != "" && publishTopicKey != "" {
		o.lock.Lock()
		defer o.lock.Unlock()

		if outboxPubsub == "" {
			outboxPubsub = publishPubSub
		}

		o.outboxStores[stateStore.Name] = outboxConfig{
			publishPubSub:                 publishPubSub,
			publishTopic:                  publishTopicKey,
			outboxPubsub:                  outboxPubsub,
			outboxDiscardWhenMissingState: outboxDiscardWhenMissingState,
		}
	}
}

// Enabled returns a bool to indicate if a state store has outbox configured
func (o *outboxImpl) Enabled(stateStore string) bool {
	o.lock.RLock()
	defer o.lock.RUnlock()

	_, ok := o.outboxStores[stateStore]

	return ok
}

func transaction() (state.TransactionalStateOperation, error) {
	uid, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}

	return state.SetRequest{
		Key:   outboxStatePrefix + "-" + uid.String(),
		Value: "0",
	}, nil
}

// PublishInternal publishes the state to an internal topic for outbox processing and returns the updated list of transactions
func (o *outboxImpl) PublishInternal(ctx context.Context, stateStore string, operations []state.TransactionalStateOperation, source, traceID, traceState string) ([]state.TransactionalStateOperation, error) {
	o.lock.RLock()
	c, ok := o.outboxStores[stateStore]
	o.lock.RUnlock()

	if !ok {
		return nil, fmt.Errorf("error publishing internal outbox message: could not find outbox configuration on state store %s", stateStore)
	}

	projections := map[string]state.SetRequest{}

	for i, op := range operations {
		sr, ok := op.(state.SetRequest)

		if ok {
			for k, v := range sr.Metadata {
				if k == "outbox.projection" && kitstrings.IsTruthy(v) {
					projections[sr.Key] = sr

					operations = append(operations[:i], operations[i+1:]...)
				}
			}
		}
	}

	for _, op := range operations {
		sr, ok := op.(state.SetRequest)
		if ok {
			tr, err := transaction()
			if err != nil {
				return nil, err
			}

			var (
				payload     any
				contentType string
			)

			if proj, ok := projections[sr.Key]; ok {
				payload = proj.Value

				if proj.ContentType != nil {
					contentType = *proj.ContentType
				} else if ct, ok := proj.Metadata[metadata.ContentType]; ok {
					contentType = ct
				}
			} else {
				payload = sr.Value

				if sr.ContentType != nil {
					contentType = *sr.ContentType
				} else if ct, ok := sr.Metadata[metadata.ContentType]; ok {
					contentType = ct
				}
			}

			var ceData []byte

			bt, ok := payload.([]byte)
			if ok {
				ceData = bt
			} else if contentType != "" && strings.EqualFold(contentType, "application/json") {
				b, sErr := json.Marshal(payload)
				if sErr != nil {
					return nil, sErr
				}

				ceData = b
			} else {
				ceData = fmt.Appendf(nil, "%v", payload)
			}

			var dataContentType string
			if contentType != "" {
				dataContentType = contentType
			}

			ce := contribPubsub.NewCloudEventsEnvelope(tr.GetKey(), source, "", "", "", c.outboxPubsub, dataContentType, ceData, "", traceState)
			ce[contribPubsub.TraceIDField] = traceID

			for k, v := range op.GetMetadata() {
				if k == contribPubsub.DataField || k == contribPubsub.IDField {
					continue
				}

				ce[k] = v
			}

			data, err := json.Marshal(ce)
			if err != nil {
				return nil, err
			}

			err = o.publisher.Publish(ctx, &contribPubsub.PublishRequest{
				PubsubName: c.outboxPubsub,
				Data:       data,
				Topic:      outboxTopic(source, c.publishTopic, o.namespace),
			}, TransportModeGRPC)
			if err != nil {
				return nil, err
			}

			operations = append(operations, tr)
		}
	}

	return operations, nil
}

// isOutboxStateKey reports whether key has the form of the outbox state keys
// created by transaction.
func isOutboxStateKey(key string) bool {
	id, ok := strings.CutPrefix(key, outboxStatePrefix+"-")
	return ok && uuid.Validate(id) == nil
}

func outboxTopic(appID, topic, namespace string) string {
	return namespace + appID + topic + "outbox"
}

func (o *outboxImpl) SubscribeToInternalTopics(ctx context.Context, appID string) error {
	o.lock.RLock()
	defer o.lock.RUnlock()

	for stateStore, c := range o.outboxStores {
		outboxPubsub, ok := o.getPubsubFn(c.outboxPubsub)
		if !ok {
			outboxLogger.Warnf("could not subscribe to internal outbox topic: outbox pubsub %s not loaded", c.outboxPubsub)
			continue
		}

		outboxPubsub.Subscribe(o.componentContext(ctx), contribPubsub.SubscribeRequest{
			Topic: outboxTopic(appID, c.publishTopic, o.namespace),
		}, func(ctx context.Context, msg *contribPubsub.NewMessage) error {
			// The per-message context originates from the pubsub component, so
			// re-attach the workload's SPIFFE identity for the state operations
			// (Get/Delete) this handler performs directly.
			ctx = o.componentContext(ctx)

			var cloudEvent map[string]any

			err := json.Unmarshal(msg.Data, &cloudEvent)
			if err != nil {
				return err
			}

			stateKey := o.cloudEventExtractorFn(cloudEvent, contribPubsub.IDField)
			if !isOutboxStateKey(stateKey) {
				outboxLogger.Warnf("dropping message on internal outbox topic %s: id is not an outbox state key", msg.Topic)
				return nil
			}

			store, ok := o.getStateFn(stateStore)
			if !ok {
				return fmt.Errorf("cannot get outbox state: state store %s not found", stateStore)
			}

			time.Sleep(defaultStateScanDelay)

			// NewExponentialBackOff sets Stop, which ends the retries once
			// MaxElapsedTime has passed. A struct literal leaves it at zero, and
			// backoff.Retry then retries without delay and never returns.
			// WithContext ends the retries when the message context is done.
			bo := backoff.WithContext(backoff.NewExponentialBackOff(
				backoff.WithInitialInterval(time.Millisecond*500),
				backoff.WithMaxInterval(time.Second*3),
				backoff.WithMaxElapsedTime(time.Second*10),
				backoff.WithMultiplier(3),
				backoff.WithRandomizationFactor(0.1),
			), ctx)

			err = backoff.Retry(func() error {
				resp, sErr := store.Get(ctx, &state.GetRequest{
					Key: stateKey,
				})
				if sErr != nil {
					return sErr
				}

				if resp != nil && len(resp.Data) > 0 {
					return nil
				}

				return fmt.Errorf("cannot publish outbox message to topic %s with pubsub %s: %w", c.publishTopic, c.publishPubSub, errOutboxStateNotFound)
			}, bo)
			if err != nil {
				// A message whose context ended was not looked up to the end,
				// so it is rejected rather than discarded.
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}

				if errors.Is(err, errOutboxStateNotFound) && c.outboxDiscardWhenMissingState {
					outboxLogger.Errorf("failed to publish outbox topic to pubsub %s: %s, discarding message", c.publishPubSub, err)
					//lint:ignore nilerr dropping message
					return nil
				}

				outboxLogger.Errorf("failed to publish outbox topic to pubsub %s: %s, rejecting for later processing", c.publishPubSub, err)

				return err
			}

			cloudEvent[contribPubsub.TopicField] = c.publishTopic
			cloudEvent[contribPubsub.PubsubField] = c.publishPubSub

			b, err := json.Marshal(cloudEvent)
			if err != nil {
				return err
			}

			contentType, ok := cloudEvent[contribPubsub.DataContentTypeField].(string)
			if !ok {
				contentType = contribPubsub.DefaultCloudEventDataContentType
			}

			err = o.publisher.Publish(ctx, &contribPubsub.PublishRequest{
				PubsubName:  c.publishPubSub,
				Data:        b,
				Topic:       c.publishTopic,
				ContentType: &contentType,
			}, TransportModeGRPC)
			if err != nil {
				return err
			}

			err = backoff.Retry(func() error {
				err = store.Delete(ctx, &state.DeleteRequest{
					Key: stateKey,
				})
				if err != nil {
					return err
				}

				return nil
			}, bo)

			return err
		})
	}

	return nil
}
