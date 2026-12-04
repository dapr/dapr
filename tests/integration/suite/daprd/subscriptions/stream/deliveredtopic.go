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

package stream

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	compv1pb "github.com/dapr/dapr/pkg/proto/components/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/pubsub"
	inmemory "github.com/dapr/dapr/tests/integration/framework/process/pubsub/in-memory"
	"github.com/dapr/dapr/tests/integration/framework/socket"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(deliveredtopic))
}

// deliveredtopic ensures that a streaming subscription receives messages the
// component delivers on a different topic than the one subscribed to, as
// Pulsar topicsPattern, MQTT wildcards and MQTT shared subscriptions do.
type deliveredtopic struct {
	daprd      *daprd.Daprd
	deliveries chan *compv1pb.PullMessagesResponse
	acks       chan *compv1pb.PullMessagesRequest
}

func (d *deliveredtopic) Setup(t *testing.T) []framework.Option {
	os.SkipWindows(t)

	d.deliveries = make(chan *compv1pb.PullMessagesResponse, 2)
	d.acks = make(chan *compv1pb.PullMessagesRequest, 2)

	sock := socket.New(t)
	broker := pubsub.New(t,
		pubsub.WithSocket(sock),
		pubsub.WithPullMessagesChannel(d.acks, d.deliveries),
		pubsub.WithPubSub(inmemory.NewWrappedInMemory(t)),
	)

	d.daprd = daprd.New(t,
		daprd.WithSocket(t, sock),
		daprd.WithResourceFiles(fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mypub
spec:
  type: pubsub.%s
  version: v1
`, broker.SocketName())),
	)

	return []framework.Option{
		framework.WithProcesses(broker, d.daprd),
	}
}

func (d *deliveredtopic) Run(t *testing.T, ctx context.Context) {
	d.daprd.WaitUntilRunning(t, ctx)

	stream, err := d.daprd.GRPCClient(t, ctx).SubscribeTopicEventsAlpha1(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&rtv1.SubscribeTopicEventsRequestAlpha1{
		SubscribeTopicEventsRequestType: &rtv1.SubscribeTopicEventsRequestAlpha1_InitialRequest{
			InitialRequest: &rtv1.SubscribeTopicEventsRequestInitialAlpha1{
				PubsubName: "mypub", Topic: "orders-pattern",
			},
		},
	}))
	resp, err := stream.Recv()
	require.NoError(t, err)
	require.NotNil(t, resp.GetInitialResponse())

	topics := make(chan string, 2)
	go func() {
		for {
			event, rerr := stream.Recv()
			if rerr != nil {
				return
			}
			msg := event.GetEventMessage()
			topics <- msg.GetTopic()
			_ = stream.Send(&rtv1.SubscribeTopicEventsRequestAlpha1{
				SubscribeTopicEventsRequestType: &rtv1.SubscribeTopicEventsRequestAlpha1_EventProcessed{
					EventProcessed: &rtv1.SubscribeTopicEventsRequestProcessedAlpha1{
						Id:     msg.GetId(),
						Status: &rtv1.TopicEventResponse{Status: rtv1.TopicEventResponse_SUCCESS},
					},
				},
			})
		}
	}()

	for i, topic := range []string{"orders-a", "orders-b"} {
		d.deliveries <- &compv1pb.PullMessagesResponse{
			Id:        fmt.Sprintf("msg-%d", i),
			TopicName: topic,
			Data: fmt.Appendf(nil,
				`{"specversion":"1.0","id":"event-%d","source":"foo","type":"com.dapr.event.sent","pubsubname":"mypub","topic":%q,"datacontenttype":"text/plain","data":"hello"}`,
				i, topic),
		}
	}

	var received []string
	acked := make(map[string]bool)
	for len(acked) < 2 || len(received) < 2 {
		select {
		case topic := <-topics:
			received = append(received, topic)
		case ack := <-d.acks:
			assert.Empty(t, ack.GetAckError().GetMessage())
			acked[ack.GetAckMessageId()] = true
		case <-time.After(10 * time.Second):
			require.FailNow(t, "not every delivery completed", "acked %v, topics received %v", acked, received)
		}
	}

	// The client sees the topic each message arrived on.
	assert.ElementsMatch(t, []string{"orders-a", "orders-b"}, received)
}
