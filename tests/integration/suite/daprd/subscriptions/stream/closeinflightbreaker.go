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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/pubsub/broker"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(closeinflightbreaker))
}

// closeinflightbreaker is closeinflight with a circuit breaker on the inbound
// policy and a dead letter topic on the stream. The closed stream trips the
// breaker, and the retry after it is rejected by the open breaker. daprd must
// still leave the message for the broker to redeliver, rather than let that
// rejection replace the closure and divert the message to the dead letter
// topic.
type closeinflightbreaker struct {
	daprd  *daprd.Daprd
	broker *broker.Broker
}

func (c *closeinflightbreaker) Setup(t *testing.T) []framework.Option {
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
  name: pubsub-bounded-retry-breaker
spec:
  policies:
    retries:
      pubsubRetry:
        duration: 10ms
        maxRetries: 2
        policy: constant
    circuitBreakers:
      pubsubBreaker:
        maxRequests: 1
        timeout: 30s
        trip: consecutiveFailures >= 1
  targets:
    components:
      mypub:
        inbound:
          retry: pubsubRetry
          circuitBreaker: pubsubBreaker
      inmem:
        inbound:
          retry: pubsubRetry
`),
	)...)

	return []framework.Option{
		framework.WithProcesses(c.broker, c.daprd),
	}
}

func (c *closeinflightbreaker) Run(t *testing.T, ctx context.Context) {
	c.daprd.WaitUntilRunning(t, ctx)
	dapr := c.daprd.GRPCClient(t, ctx)

	actx, closeA := context.WithCancel(ctx)
	t.Cleanup(closeA)
	bctx, closeB := context.WithCancel(ctx)
	t.Cleanup(closeB)

	// A is on its own pubsub so the broker, which serves every topic from one
	// queue, only has B's message to deliver.
	streamA, err := client.SubscribeStream(actx, dapr, "inmem", "a")
	require.NoError(t, err)
	streamB, err := dapr.SubscribeTopicEventsAlpha1(bctx)
	require.NoError(t, err)
	require.NoError(t, streamB.Send(&rtv1.SubscribeTopicEventsRequestAlpha1{
		SubscribeTopicEventsRequestType: &rtv1.SubscribeTopicEventsRequestAlpha1_InitialRequest{
			InitialRequest: &rtv1.SubscribeTopicEventsRequestInitialAlpha1{
				PubsubName: "mypub", Topic: "b", DeadLetterTopic: new("b-dead"),
			},
		},
	}))
	initial, err := streamB.Recv()
	require.NoError(t, err)
	require.NotNil(t, initial.GetInitialResponse())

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
	// stopped. B's closure trips the breaker, and B's retry is rejected by it.
	closeA()
	time.Sleep(50 * time.Millisecond)
	closeB()

	select {
	case req := <-acks:
		assert.Failf(t, "a message in flight to a closed stream must be left for redelivery, not sent to the dead letter topic", "got ack: %v", req)
	case <-time.After(3 * time.Second):
	}
}
