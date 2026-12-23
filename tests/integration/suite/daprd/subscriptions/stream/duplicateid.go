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
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/pubsub"
	inmemory "github.com/dapr/dapr/tests/integration/framework/process/pubsub/in-memory"
	"github.com/dapr/dapr/tests/integration/framework/socket"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(duplicateid))
}

// duplicateid ensures that two messages carrying the same cloud event ID,
// delivered to a streaming subscription at the same time, are both answered.
// The client names the event it processed by ID only, so the second delivery
// used to take over the response of the first, which then never completed.
type duplicateid struct {
	daprd      *daprd.Daprd
	deliveries chan *compv1pb.PullMessagesResponse
	acks       chan *compv1pb.PullMessagesRequest
}

func (d *duplicateid) Setup(t *testing.T) []framework.Option {
	os.SkipWindows(t)

	d.deliveries = make(chan *compv1pb.PullMessagesResponse, 3)
	d.acks = make(chan *compv1pb.PullMessagesRequest, 3)

	// The pluggable component hands each message to daprd in its own
	// goroutine, so deliveries overlap.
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

func (d *duplicateid) Run(t *testing.T, ctx context.Context) {
	d.daprd.WaitUntilRunning(t, ctx)

	stream, err := client.SubscribeStream(ctx, d.daprd.GRPCClient(t, ctx), "mypub", "orders")
	require.NoError(t, err)

	events := make(chan string, 3)
	go func() {
		for {
			event, rerr := stream.Recv()
			if rerr != nil {
				return
			}
			events <- event.GetEventMessage().GetId()
		}
	}()

	// Two messages with the same event ID, then one with another. The last
	// one reaching the client shows daprd has been handed the first two.
	for i, eventID := range []string{"same", "same", "other"} {
		d.deliveries <- &compv1pb.PullMessagesResponse{
			Id:        fmt.Sprintf("msg-%d", i),
			TopicName: "orders",
			Data: fmt.Appendf(nil,
				`{"specversion":"1.0","id":%q,"source":"foo","type":"com.dapr.event.sent","pubsubname":"mypub","topic":"orders","datacontenttype":"text/plain","data":"hello"}`,
				eventID),
		}
	}

	processed := func(eventID string) {
		require.NoError(t, stream.Send(&rtv1.SubscribeTopicEventsRequestAlpha1{
			SubscribeTopicEventsRequestType: &rtv1.SubscribeTopicEventsRequestAlpha1_EventProcessed{
				EventProcessed: &rtv1.SubscribeTopicEventsRequestProcessedAlpha1{
					Id:     eventID,
					Status: &rtv1.TopicEventResponse{Status: rtv1.TopicEventResponse_SUCCESS},
				},
			},
		}))
	}

	// Events are answered only once both IDs have been seen, so the first
	// "same" delivery is still in flight when daprd handles the second.
	var held []string
	seen := make(map[string]int)
	acked := make(map[string]bool)
	for len(acked) < 3 {
		select {
		case eventID := <-events:
			seen[eventID]++
			held = append(held, eventID)
			if seen["same"] > 0 && seen["other"] > 0 {
				for _, id := range held {
					processed(id)
				}
				held = nil
			}
		case ack := <-d.acks:
			assert.Empty(t, ack.GetAckError().GetMessage())
			acked[ack.GetAckMessageId()] = true
		case <-time.After(10 * time.Second):
			require.FailNow(t, "not every delivery completed", "acked %v, events seen %v", acked, seen)
		}
	}

	assert.Equal(t, map[string]int{"same": 2, "other": 1}, seen)
}
