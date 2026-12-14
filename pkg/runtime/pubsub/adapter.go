/*
Copyright 2021 The Dapr Authors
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
	"slices"
	"strings"

	contribPubsub "github.com/dapr/components-contrib/pubsub"
	rtv1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
)

// PubsubItem is a pubsub component with its scoped subscriptions and
// publishings.
type PubsubItem struct {
	Component           contribPubsub.PubSub
	ScopedSubscriptions []string
	ScopedPublishings   []string
	AllowedTopics       []string
	ProtectedTopics     []string
	NamespaceScoped     bool
}

// TopicKey uniquely identifies a pubsub+topic combination
type TopicKey string

// ConnectionID uniquely identifies a connection
type ConnectionID uint64

// Adapter is the interface for message buses.
type Adapter interface {
	Publish(context.Context, *contribPubsub.PublishRequest, TransportMode) error
	BulkPublish(context.Context, *contribPubsub.BulkPublishRequest, TransportMode) (contribPubsub.BulkPublishResponse, error)
}

type AdapterStreamer interface {
	// Subscribe registers the stream connection, calls start, sends the
	// initial response and then blocks receiving from the stream. Messages
	// published once start has begun are delivered after the initial response.
	Subscribe(stream rtv1pb.Dapr_SubscribeTopicEventsAlpha1Server, req *rtv1pb.SubscribeTopicEventsRequestInitialAlpha1, connectionID ConnectionID, start func() error) error
	Publish(context.Context, *SubscribedMessage) (*rtv1pb.SubscribeTopicEventsRequestProcessedAlpha1, error)
	StreamerKey(pubsub, topic string) string
	Close(key string, connectionID ConnectionID)
}

func IsOperationAllowed(topic string, pubSub *PubsubItem, scopedTopics []string) bool {
	var inAllowedTopics, inProtectedTopics bool

	// first check if allowedTopics contain it
	if len(pubSub.AllowedTopics) > 0 {
		if slices.Contains(pubSub.AllowedTopics, topic) {
			inAllowedTopics = true
		}

		if !inAllowedTopics {
			return false
		}
	}

	// check if topic is protected
	if len(pubSub.ProtectedTopics) > 0 {
		if slices.Contains(pubSub.ProtectedTopics, topic) {
			inProtectedTopics = true
		}
	}

	// if topic is protected then a scope must be applied
	if !inProtectedTopics && len(scopedTopics) == 0 {
		return true
	}

	// check if a granular scope has been applied
	allowedScope := slices.Contains(scopedTopics, topic)

	return allowedScope
}

// topicsPatternKey is subscription metadata which makes a component consume
// from every topic matching a pattern instead of the subscribed topic.
const topicsPatternKey = "topicsPattern"

// IsSubscriptionAllowed returns whether the app may subscribe to topic with
// the given subscription metadata. On top of IsOperationAllowed, it refuses
// subscriptions whose reach cannot be checked against the topic restrictions
// of the component: a topics pattern in the metadata, and wildcard topics
// which could match a protected topic.
func IsSubscriptionAllowed(topic string, metadata map[string]string, pubSub *PubsubItem) bool {
	if !IsOperationAllowed(topic, pubSub, pubSub.ScopedSubscriptions) {
		return false
	}

	if len(pubSub.AllowedTopics) > 0 || len(pubSub.ProtectedTopics) > 0 || len(pubSub.ScopedSubscriptions) > 0 {
		for k, v := range metadata {
			if v != "" && strings.EqualFold(k, topicsPatternKey) {
				return false
			}
		}
	}

	// A wildcard topic is never in ProtectedTopics by name, so it must be
	// scoped to the app explicitly.
	if len(pubSub.ProtectedTopics) > 0 && isWildcardTopic(topic) {
		return slices.Contains(pubSub.ScopedSubscriptions, topic)
	}

	return true
}

// IsDeliveryAllowed returns whether a message which the component reports as
// coming from msgTopic may be delivered to a subscription on subscribedTopic.
// It stops a subscription which expands to several topics from delivering
// messages of a protected topic the app is not scoped to.
func IsDeliveryAllowed(subscribedTopic, msgTopic string, pubSub *PubsubItem) bool {
	return msgTopic == subscribedTopic ||
		!slices.Contains(pubSub.ProtectedTopics, msgTopic) ||
		slices.Contains(pubSub.ScopedSubscriptions, msgTopic)
}

// isWildcardTopic returns whether topic uses the wildcard or shared
// subscription syntax of a supported broker (in-memory, MQTT, NATS, RabbitMQ).
func isWildcardTopic(topic string) bool {
	return strings.ContainsAny(topic, "*#+>") || strings.HasPrefix(topic, "$share/")
}
