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

package scopes

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/subscriber"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(topicspattern))
}

// topicspattern verifies that a subscription carrying `topicsPattern`
// metadata, which widens it beyond its topic, is refused on a component with
// topic restrictions and accepted on a component without any.
type topicspattern struct {
	app     *subscriber.Subscriber
	daprd   *daprd.Daprd
	refused *logline.LogLine
}

func (p *topicspattern) Setup(t *testing.T) []framework.Option {
	md := map[string]string{"topicsPattern": "orders.*"}
	p.app = subscriber.New(t,
		subscriber.WithRoutes("/restricted", "/open"),
		subscriber.WithProgrammaticSubscriptions(
			subscriber.SubscriptionJSON{PubsubName: "open", Topic: "orders", Route: "/open", Metadata: md},
			subscriber.SubscriptionJSON{PubsubName: "restricted", Topic: "orders", Route: "/restricted", Metadata: md},
		),
	)

	// Logged once every subscription has been attempted, so the `open`
	// subscription is active by then.
	p.refused = logline.New(t, logline.WithStdoutLineContains(
		"failed to subscribe to topics: subscription to topic 'orders' on pubsub 'restricted' is not allowed",
	))

	p.daprd = daprd.New(t,
		daprd.WithAppPort(p.app.Port()),
		daprd.WithLogLineStdout(p.refused),
		daprd.WithResourceFiles(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: restricted
spec:
  type: pubsub.in-memory
  version: v1
  metadata:
  - name: allowedTopics
    value: "orders"
---
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: open
spec:
  type: pubsub.in-memory
  version: v1
`),
	)

	return []framework.Option{
		framework.WithProcesses(p.refused, p.app, p.daprd),
	}
}

func (p *topicspattern) Run(t *testing.T, ctx context.Context) {
	p.daprd.WaitUntilRunning(t, ctx)
	p.refused.EventuallyFoundAll(t)

	p.app.Publish(t, ctx, subscriber.PublishRequest{
		Daprd: p.daprd, PubSubName: "restricted", Topic: "orders", Data: `{"n":1}`,
	})
	p.app.Publish(t, ctx, subscriber.PublishRequest{
		Daprd: p.daprd, PubSubName: "open", Topic: "orders", Data: `{"n":2}`,
	})

	ev := p.app.Receive(t, ctx)
	assert.Equal(t, "/open", ev.Route)
	assert.JSONEq(t, `{"n":2}`, string(ev.Data()))
	p.app.AssertEventChanLen(t, 0)
}
