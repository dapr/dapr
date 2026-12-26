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

package http

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/subscriber"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(bulkmetrics))
}

type bulkmetrics struct {
	daprd *daprd.Daprd
	sub   *subscriber.Subscriber
}

func (b *bulkmetrics) Setup(t *testing.T) []framework.Option {
	b.sub = subscriber.New(t,
		subscriber.WithRoutes("/events"),
		subscriber.WithProgrammaticSubscriptions(
			subscriber.SubscriptionJSON{PubsubName: "mypub", Topic: "orders", Route: "/events"},
			subscriber.SubscriptionJSON{PubsubName: "mypub", Topic: "invoices", Route: "/events"},
		),
	)
	b.daprd = daprd.New(t,
		daprd.WithAppPort(b.sub.Port()),
		daprd.WithAppProtocol("http"),
		daprd.WithResourceFiles(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mypub
spec:
  type: pubsub.in-memory
  version: v1
`))
	return []framework.Option{framework.WithProcesses(b.sub, b.daprd)}
}

func (b *bulkmetrics) Run(t *testing.T, ctx context.Context) {
	b.daprd.WaitUntilRunning(t, ctx)

	b.sub.PublishBulk(t, ctx, subscriber.PublishBulkRequest{
		Daprd: b.daprd, PubSubName: "mypub", Topic: "orders",
		Entries: []subscriber.PublishBulkRequestEntry{
			{EntryID: "1", Event: "one", ContentType: "text/plain"},
			{EntryID: "2", Event: "two", ContentType: "text/plain"},
			{EntryID: "3", Event: "three", ContentType: "text/plain"},
		},
	})
	client := b.daprd.GRPCClient(t, ctx)
	resp, err := client.BulkPublishEvent(ctx, &rtv1.BulkPublishRequest{
		PubsubName: "mypub", Topic: "orders",
		Entries: []*rtv1.BulkPublishRequestEntry{
			{EntryId: "4", Event: []byte("four"), ContentType: "text/plain"},
			{EntryId: "5", Event: []byte("five"), ContentType: "text/plain"},
		},
	})
	require.NoError(t, err)
	require.Empty(t, resp.GetFailedEntries())

	b.sub.PublishBulk(t, ctx, subscriber.PublishBulkRequest{
		Daprd: b.daprd, PubSubName: "mypub", Topic: "invoices",
		Entries: []subscriber.PublishBulkRequestEntry{
			{EntryID: "6", Event: "six", ContentType: "text/plain"},
			{EntryID: "7", Event: "seven", ContentType: "text/plain"},
			{EntryID: "8", Event: "eight", ContentType: "text/plain"},
			{EntryID: "9", Event: "nine", ContentType: "text/plain"},
		},
	})
	for range 9 {
		b.sub.Receive(t, ctx)
	}
	b.sub.AssertEventChanLen(t, 0)

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		metrics := b.daprd.Metrics(c, ctx)
		const batches = "dapr_component_pubsub_egress_bulk_count"
		const events = "dapr_component_pubsub_egress_bulk_event_count"
		assert.InDelta(c, 2.0, metrics.SumWithLabels(batches, "component:mypub", "topic:orders", "success:true"), 0)
		assert.InDelta(c, 1.0, metrics.SumWithLabels(batches, "component:mypub", "topic:invoices", "success:true"), 0)
		assert.InDelta(c, 5.0, metrics.SumWithLabels(events, "component:mypub", "topic:orders", "success:true"), 0)
		assert.InDelta(c, 4.0, metrics.SumWithLabels(events, "component:mypub", "topic:invoices", "success:true"), 0)
	}, 10*time.Second, 50*time.Millisecond)
}
