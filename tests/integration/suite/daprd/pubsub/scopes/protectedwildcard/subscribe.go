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

package protectedwildcard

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
	suite.Register(new(subscribe))
}

// subscribe verifies that an app which is not scoped to a protected
// topic cannot receive its messages through a wildcard subscription.
type subscribe struct {
	app     *subscriber.Subscriber
	daprd   *daprd.Daprd
	refused *logline.LogLine
}

func (p *subscribe) Setup(t *testing.T) []framework.Option {
	p.app = subscriber.New(t,
		subscriber.WithRoutes("/everything", "/open"),
		subscriber.WithProgrammaticSubscriptions(
			// Subscriptions start in this order, so the refusal of "*" being
			// logged shows that "open" is already subscribed.
			subscriber.SubscriptionJSON{PubsubName: "mypub", Topic: "open", Route: "/open"},
			subscriber.SubscriptionJSON{PubsubName: "mypub", Topic: "*", Route: "/everything"},
		),
	)

	p.refused = logline.New(t, logline.WithStdoutLineContains(
		"subscription to topic '*' on pubsub 'mypub' is not allowed",
	))

	// The in-memory bus lives inside the sidecar, so app1 is given the
	// publishing scope for the protected topic to be able to publish to it.
	p.daprd = daprd.New(t,
		daprd.WithAppID("app1"),
		daprd.WithAppPort(p.app.Port()),
		daprd.WithLogLineStdout(p.refused),
		daprd.WithResourceFiles(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mypub
spec:
  type: pubsub.in-memory
  version: v1
  metadata:
  - name: protectedTopics
    value: "payments"
  - name: subscriptionScopes
    value: "app2=payments"
  - name: publishingScopes
    value: "app1=payments,open"
`),
	)

	return []framework.Option{
		framework.WithProcesses(p.refused, p.app, p.daprd),
	}
}

func (p *subscribe) Run(t *testing.T, ctx context.Context) {
	p.daprd.WaitUntilRunning(t, ctx)
	p.refused.EventuallyFoundAll(t)

	p.app.Publish(t, ctx, subscriber.PublishRequest{
		Daprd: p.daprd, PubSubName: "mypub", Topic: "payments", Data: `{"card":"4111"}`,
	})
	p.app.Publish(t, ctx, subscriber.PublishRequest{
		Daprd: p.daprd, PubSubName: "mypub", Topic: "open", Data: `{"hello":"world"}`,
	})

	ev := p.app.Receive(t, ctx)
	assert.Equal(t, "/open", ev.Route)
	assert.JSONEq(t, `{"hello":"world"}`, string(ev.Data()))
	p.app.AssertEventChanLen(t, 0)
}
