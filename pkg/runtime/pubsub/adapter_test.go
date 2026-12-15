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

package pubsub

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsOperationAllowed(t *testing.T) {
	t.Run("test protected topics, no scopes, operation not allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic1", &PubsubItem{ProtectedTopics: []string{"topic1"}}, nil)
		assert.False(t, a)
	})

	t.Run("test allowed topics, no scopes, operation allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic1", &PubsubItem{AllowedTopics: []string{"topic1"}}, nil)
		assert.True(t, a)
	})

	t.Run("test allowed topics, no scopes, operation not allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic2", &PubsubItem{AllowedTopics: []string{"topic1"}}, nil)
		assert.False(t, a)
	})

	t.Run("test other protected topics, no allowed topics, no scopes, operation allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic2", &PubsubItem{ProtectedTopics: []string{"topic1"}}, nil)
		assert.True(t, a)
	})

	t.Run("test allowed topics, with scopes, operation allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic1", &PubsubItem{AllowedTopics: []string{"topic1"}, ScopedPublishings: []string{"topic1"}}, nil)
		assert.True(t, a)
	})

	t.Run("test protected topics, with scopes, operation allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic1", &PubsubItem{ProtectedTopics: []string{"topic1"}, ScopedPublishings: []string{"topic1"}}, []string{"topic1"})
		assert.True(t, a)
	})

	t.Run("topic in allowed topics, not in existing publishing scopes, operation not allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic1", &PubsubItem{AllowedTopics: []string{"topic1"}, ScopedPublishings: []string{"topic2"}}, []string{"topic2"})
		assert.False(t, a)
	})

	t.Run("topic in protected topics, not in existing publishing scopes, operation not allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic1", &PubsubItem{ProtectedTopics: []string{"topic1"}, ScopedPublishings: []string{"topic2"}}, nil)
		assert.False(t, a)
	})

	t.Run("topic in allowed topics, not in publishing scopes, operation allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic1", &PubsubItem{AllowedTopics: []string{"topic1"}, ScopedPublishings: []string{}}, nil)
		assert.True(t, a)
	})

	t.Run("topic in protected topics, not in publishing scopes, operation not allowed", func(t *testing.T) {
		a := IsOperationAllowed("topic1", &PubsubItem{ProtectedTopics: []string{"topic1"}, ScopedPublishings: []string{}}, nil)
		assert.False(t, a)
	})

	t.Run("topics A and B in allowed topics, A in publishing scopes, operation allowed for A only", func(t *testing.T) {
		pubsub := &PubsubItem{AllowedTopics: []string{"A", "B"}, ScopedPublishings: []string{"A"}}
		a := IsOperationAllowed("A", pubsub, []string{"A"})
		assert.True(t, a)

		b := IsOperationAllowed("B", pubsub, []string{"A"})
		assert.False(t, b)
	})

	t.Run("topics A and B in protected topics, A in publishing scopes, operation allowed for A only", func(t *testing.T) {
		pubSub := &PubsubItem{ProtectedTopics: []string{"A", "B"}, ScopedPublishings: []string{"A"}}
		a := IsOperationAllowed("A", pubSub, []string{"A"})
		assert.True(t, a)

		b := IsOperationAllowed("B", pubSub, []string{"A"})
		assert.False(t, b)
	})
}

func TestIsSubscriptionAllowed(t *testing.T) {
	pattern := map[string]string{"TopicsPattern": "persistent://public/default/.*"}

	tests := map[string]struct {
		topic    string
		metadata map[string]string
		pubsub   *PubsubItem
		exp      bool
	}{
		"no restrictions, wildcard allowed":              {"*", nil, &PubsubItem{}, true},
		"no restrictions, topics pattern allowed":        {"t", pattern, &PubsubItem{}, true},
		"protected topic without scope refused":          {"secret", nil, &PubsubItem{ProtectedTopics: []string{"secret"}}, false},
		"unprotected topic allowed":                      {"open", nil, &PubsubItem{ProtectedTopics: []string{"secret"}}, true},
		"wildcard refused when topics are protected":     {"*", nil, &PubsubItem{ProtectedTopics: []string{"secret"}}, false},
		"mqtt wildcards refused when topics protected":   {"a/+/b", nil, &PubsubItem{ProtectedTopics: []string{"a/x/b"}}, false},
		"mqtt multi-level refused when topics protected": {"a/#", nil, &PubsubItem{ProtectedTopics: []string{"a/x/b"}}, false},
		"nats wildcard refused when topics protected":    {"a.>", nil, &PubsubItem{ProtectedTopics: []string{"a.x"}}, false},
		"shared subscription refused when protected":     {"$share/g/secret", nil, &PubsubItem{ProtectedTopics: []string{"secret"}}, false},
		"wildcard scoped to the app allowed":             {"a/#", nil, &PubsubItem{ProtectedTopics: []string{"a/x"}, ScopedSubscriptions: []string{"a/#"}}, true},
		"wildcard not in scopes refused":                 {"a/#", nil, &PubsubItem{ScopedSubscriptions: []string{"a/x"}}, false},
		"topics pattern refused with protected topics":   {"open", pattern, &PubsubItem{ProtectedTopics: []string{"secret"}}, false},
		"topics pattern refused with allowed topics":     {"open", pattern, &PubsubItem{AllowedTopics: []string{"open"}}, false},
		"topics pattern refused with scopes":             {"open", pattern, &PubsubItem{ScopedSubscriptions: []string{"open"}}, false},
		"empty topics pattern ignored":                   {"open", map[string]string{"topicsPattern": ""}, &PubsubItem{AllowedTopics: []string{"open"}}, true},
		"other metadata allowed":                         {"open", map[string]string{"rawPayload": "true"}, &PubsubItem{AllowedTopics: []string{"open"}}, true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.exp, IsSubscriptionAllowed(test.topic, test.metadata, test.pubsub))
		})
	}
}

func TestIsDeliveryAllowed(t *testing.T) {
	ps := &PubsubItem{ProtectedTopics: []string{"a/secret", "a/mine"}, ScopedSubscriptions: []string{"a/#", "a/mine"}}

	assert.True(t, IsDeliveryAllowed("a/#", "a/#", ps))
	assert.True(t, IsDeliveryAllowed("a/#", "a/open", ps))
	assert.True(t, IsDeliveryAllowed("a/#", "a/mine", ps))
	assert.False(t, IsDeliveryAllowed("a/#", "a/secret", ps))
	assert.True(t, IsDeliveryAllowed("a/secret", "a/secret", ps))
	assert.True(t, IsDeliveryAllowed("t", "persistent://public/default/t", &PubsubItem{AllowedTopics: []string{"t"}}))
}
