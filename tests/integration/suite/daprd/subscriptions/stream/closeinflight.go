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

	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/pubsub/broker"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(closeinflight))
}

// closeinflight closes a stream while a message is in flight to it, after its
// subscription can be stopped and its inbound retry policy has run out. daprd
// must leave the message for the broker to redeliver rather than settle it as
// a failed delivery.
type closeinflight struct {
	daprd  *daprd.Daprd
	broker *broker.Broker
}

func (c *closeinflight) Setup(t *testing.T) []framework.Option {
	os.SkipWindows(t)

	c.broker = broker.New(t)
	c.daprd = daprd.New(t, c.broker.DaprdOptions(t, "mypub",
		daprd.WithResourceFiles(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: inmem
spec:
  type: pubsub.in-memory
  version: v1
`, `apiVersion: dapr.io/v1alpha1
kind: Resiliency
metadata:
  name: pubsub-bounded-retry
spec:
  policies:
    retries:
      pubsubRetry:
        duration: 10ms
        maxRetries: 2
        policy: constant
  targets:
    components:
      mypub:
        inbound:
          retry: pubsubRetry
      inmem:
        inbound:
          retry: pubsubRetry
`),
	)...)

	return []framework.Option{
		framework.WithProcesses(c.broker, c.daprd),
	}
}

func (c *closeinflight) Run(t *testing.T, ctx context.Context) {
	c.daprd.WaitUntilRunning(t, ctx)
	dapr := c.daprd.GRPCClient(t, ctx)

	actx, closeA := context.WithCancel(ctx)
	t.Cleanup(closeA)
	bctx, closeB := context.WithCancel(ctx)
	t.Cleanup(closeB)

	// A is on its own pubsub so the broker, which serves every topic from one
	// queue, only has B's message to deliver.
	streamA, err := closeinflightSubscribe(actx, dapr, "inmem", "a")
	require.NoError(t, err)
	streamB, err := closeinflightSubscribe(bctx, dapr, "mypub", "b")
	require.NoError(t, err)

	_, err = dapr.PublishEvent(ctx, &rtv1.PublishEventRequest{
		PubsubName: "inmem", Topic: "a", Data: []byte(`"x"`), DataContentType: "application/json",
	})
	require.NoError(t, err)
	acks := c.broker.PublishHelloWorld("b")
	for _, stream := range []rtv1.Dapr_SubscribeTopicEventsAlpha1Client{streamA, streamB} {
		resp, rerr := stream.Recv()
		require.NoError(t, rerr)
		require.NotNil(t, resp.GetEventMessage())
	}

	// Stopping A with its message in flight holds the subscriber lock that
	// stopping any subscription takes, for hundreds of milliseconds. Closing
	// B right after A ends B's stream long before B's subscription can be
	// stopped, and B's retry policy runs out in between.
	closeA()
	time.Sleep(50 * time.Millisecond)
	closeB()

	select {
	case req := <-acks:
		assert.Failf(t, "a message in flight to a closed stream must be left for redelivery", "got ack: %v", req)
	case <-time.After(3 * time.Second):
	}
}

// closeinflightSubscribe opens a stream on pubsubName and topic and waits for
// its initial response.
func closeinflightSubscribe(ctx context.Context, dapr rtv1.DaprClient, pubsubName, topic string) (rtv1.Dapr_SubscribeTopicEventsAlpha1Client, error) {
	stream, err := dapr.SubscribeTopicEventsAlpha1(ctx)
	if err != nil {
		return nil, err
	}
	if err = stream.Send(&rtv1.SubscribeTopicEventsRequestAlpha1{
		SubscribeTopicEventsRequestType: &rtv1.SubscribeTopicEventsRequestAlpha1_InitialRequest{
			InitialRequest: &rtv1.SubscribeTopicEventsRequestInitialAlpha1{PubsubName: pubsubName, Topic: topic},
		},
	}); err != nil {
		return nil, err
	}
	resp, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	if resp.GetInitialResponse() == nil {
		return nil, fmt.Errorf("first response on %s/%s is not the initial response: %v", pubsubName, topic, resp)
	}
	return stream, nil
}
