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

package pluggable

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	compv1pb "github.com/dapr/dapr/pkg/proto/components/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/framework/process/pubsub"
	inmemory "github.com/dapr/dapr/tests/integration/framework/process/pubsub/in-memory"
	"github.com/dapr/dapr/tests/integration/framework/socket"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(nullevent))
}

// nullevent ensures a message whose body is JSON `null` (such as a Kafka
// tombstone) and which carries tracing metadata is delivered to a subscriber
// that does not use rawPayload, rather than crashing the sidecar.
type nullevent struct {
	daprd      *daprd.Daprd
	deliveries chan *compv1pb.PullMessagesResponse
	acks       chan *compv1pb.PullMessagesRequest
	bodies     chan string
}

func (n *nullevent) Setup(t *testing.T) []framework.Option {
	os.SkipWindows(t)

	n.deliveries = make(chan *compv1pb.PullMessagesResponse, 1)
	n.acks = make(chan *compv1pb.PullMessagesRequest, 1)
	n.bodies = make(chan string, 2)

	srv := app.New(t,
		app.WithHandlerFunc("/orders", func(_ http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			n.bodies <- string(b)
		}),
	)

	sock := socket.New(t)
	broker := pubsub.New(t,
		pubsub.WithSocket(sock),
		pubsub.WithPullMessagesChannel(n.acks, n.deliveries),
		pubsub.WithPubSub(inmemory.NewWrappedInMemory(t)),
	)

	n.daprd = daprd.New(t,
		daprd.WithAppPort(srv.Port()),
		daprd.WithSocket(t, sock),
		daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mypub
spec:
  type: pubsub.%s
  version: v1
---
apiVersion: dapr.io/v2alpha1
kind: Subscription
metadata:
  name: orders
spec:
  pubsubname: mypub
  topic: orders
  routes:
    default: /orders
`, broker.SocketName())),
	)

	return []framework.Option{
		framework.WithProcesses(srv, broker, n.daprd),
	}
}

func (n *nullevent) Run(t *testing.T, ctx context.Context) {
	n.daprd.WaitUntilRunning(t, ctx)
	require.Len(t, n.daprd.GetMetaSubscriptions(t, ctx), 1)

	traceparent := "00-0af7651916cd43dd8448eb211c80319c-b9c7c989f97918e1-01"

	// The ordinary event after the null one shows the subscription still works.
	for id, data := range []string{
		"null",
		`{"specversion":"1.0","id":"1","source":"foo","type":"com.dapr.event.sent","data":"hello"}`,
	} {
		id := strconv.Itoa(id)
		n.deliveries <- &compv1pb.PullMessagesResponse{
			Id:        id,
			TopicName: "orders",
			Data:      []byte(data),
			Metadata:  map[string]string{"traceid": traceparent, "traceparent": traceparent, "tracestate": "abc=xyz"},
		}

		select {
		case body := <-n.bodies:
			assert.Equal(t, data, body)
		case <-time.After(10 * time.Second):
			require.FailNow(t, "message was not delivered to the app", id)
		}

		select {
		case ack := <-n.acks:
			assert.Equal(t, id, ack.GetAckMessageId())
			assert.Empty(t, ack.GetAckError().GetMessage())
		case <-time.After(10 * time.Second):
			require.FailNow(t, "message was not acknowledged", id)
		}
	}
}
