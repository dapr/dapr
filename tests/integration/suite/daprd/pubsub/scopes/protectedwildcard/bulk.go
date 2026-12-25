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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	compv1pb "github.com/dapr/dapr/pkg/proto/components/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/subscriber"
	"github.com/dapr/dapr/tests/integration/framework/process/pubsub"
	inmemory "github.com/dapr/dapr/tests/integration/framework/process/pubsub/in-memory"
	"github.com/dapr/dapr/tests/integration/framework/socket"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(protectedwildcardbulk))
}

// protectedwildcardbulk verifies that a bulk wildcard subscription which is
// scoped to the app does not receive the messages a component reports as
// coming from a protected topic the app is not scoped to, and still receives
// the messages of other topics.
type protectedwildcardbulk struct {
	app        *subscriber.Subscriber
	daprd      *daprd.Daprd
	deliveries chan *compv1pb.PullMessagesResponse
	acks       chan *compv1pb.PullMessagesRequest
}

func (p *protectedwildcardbulk) Setup(t *testing.T) []framework.Option {
	os.SkipWindows(t)

	p.deliveries = make(chan *compv1pb.PullMessagesResponse, 1)
	p.acks = make(chan *compv1pb.PullMessagesRequest, 1)

	p.app = subscriber.New(t,
		subscriber.WithBulkRoutes("/orders"),
		subscriber.WithProgrammaticSubscriptions(
			subscriber.SubscriptionJSON{
				PubsubName: "mypub", Topic: "orders/#", Route: "/orders",
				BulkSubscribe: subscriber.BulkSubscribeJSON{Enabled: true, MaxMessagesCount: 1},
			},
		),
	)

	// The pluggable component lets the test choose the topic reported on each
	// message, as a broker expanding the wildcard (such as MQTT) does.
	sock := socket.New(t)
	broker := pubsub.New(t,
		pubsub.WithSocket(sock),
		pubsub.WithPullMessagesChannel(p.acks, p.deliveries),
		pubsub.WithPubSub(inmemory.NewWrappedInMemory(t)),
	)

	p.daprd = daprd.New(t,
		daprd.WithAppID("app1"),
		daprd.WithAppPort(p.app.Port()),
		daprd.WithSocket(t, sock),
		daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mypub
spec:
  type: pubsub.%s
  version: v1
  metadata:
  - name: protectedTopics
    value: "orders/payments"
  - name: subscriptionScopes
    value: "app1=orders/#;app2=orders/payments"
`, broker.SocketName())),
	)

	return []framework.Option{
		framework.WithProcesses(p.app, broker, p.daprd),
	}
}

func (p *protectedwildcardbulk) Run(t *testing.T, ctx context.Context) {
	p.daprd.WaitUntilRunning(t, ctx)
	require.Len(t, p.daprd.GetMetaSubscriptions(t, ctx), 1)

	// The protected message goes first and is awaited until acknowledged, so
	// it would reach the app before the other one if it were delivered.
	for _, msg := range []struct{ id, topic string }{
		{"payment", "orders/payments"},
		{"order", "orders/new"},
	} {
		p.deliveries <- &compv1pb.PullMessagesResponse{
			Id:        msg.id,
			TopicName: msg.topic,
			Data: fmt.Appendf(nil,
				`{"specversion":"1.0","id":%q,"source":"foo","type":"com.dapr.event.sent","pubsubname":"mypub","topic":%q,"datacontenttype":"application/json","data":{"foo":"bar"}}`,
				msg.id, msg.topic),
		}

		select {
		case ack := <-p.acks:
			assert.Equal(t, msg.id, ack.GetAckMessageId())
			assert.Empty(t, ack.GetAckError().GetMessage())
		case <-time.After(10 * time.Second):
			require.FailNow(t, "message was not acknowledged", msg.id)
		}
	}

	assert.Equal(t, []string{"order"}, p.app.ReceiveBulkEventIDs(t, ctx))
	p.app.AssertBulkEventChanLen(t, 0)

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, 1.0, p.daprd.Metrics(c, ctx).SumWithLabels("dapr_component_pubsub_ingress_bulk_event_count", "topic:orders/payments", "process_status:DROP"), 0)
	}, 10*time.Second, 10*time.Millisecond)
}
