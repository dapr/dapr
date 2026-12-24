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
	"encoding/json"
	nethttp "net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	frameworkos "github.com/dapr/dapr/tests/integration/framework/os"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/http/app"
	"github.com/dapr/dapr/tests/integration/framework/process/pubsub/broker"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	// One subscription per case: the in-memory test broker's PullMessages
	// stream is shared, so two concurrent subscriptions race for publishes.
	suite.Register(new(dlqErrorDetailsCE))
	suite.Register(new(dlqErrorDetailsRaw))
}

type dlqErrorDetailsCE struct {
	daprd  *daprd.Daprd
	broker *broker.Broker
}

func (d *dlqErrorDetailsCE) Setup(t *testing.T) []framework.Option {
	frameworkos.SkipWindows(t)

	appProc := app.New(t,
		app.WithHandlerFunc("/orders", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"DROP","message":"validation failed"}`))
		}),
	)

	d.broker = broker.New(t, broker.WithRecordPublishes())
	d.daprd = daprd.New(t, d.broker.DaprdOptions(t, "mypub",
		daprd.WithAppPort(appProc.Port()),
		daprd.WithAppProtocol("http"),
		daprd.WithFeatureEnabled(t, "PubsubDeadLetterErrorDetails"),
		daprd.WithResourceFiles(`apiVersion: dapr.io/v2alpha1
kind: Subscription
metadata:
 name: orders
spec:
 pubsubname: mypub
 topic: orders
 deadLetterTopic: deadletter
 routes:
  default: /orders
 metadata:
  deadLetterErrorDetails: "true"
`),
	)...)

	return []framework.Option{
		framework.WithProcesses(appProc, d.broker, d.daprd),
	}
}

func (d *dlqErrorDetailsCE) Run(t *testing.T, ctx context.Context) {
	d.daprd.WaitUntilRunning(t, ctx)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Len(c, d.daprd.GetMetaSubscriptions(c, ctx), 1)
	}, 10*time.Second, 10*time.Millisecond)

	d.broker.PublishCloudEvents(t, ctx, "orders", "ce-1")
	req := d.broker.NextPublish(t, ctx)
	assert.Equal(t, "deadletter", req.Topic)

	var envelope map[string]any
	require.NoError(t, json.Unmarshal(req.Data, &envelope))
	assert.Equal(t, "validation failed", envelope["errordetails"])
	assert.Equal(t, "ce-1", envelope["id"])
}

type dlqErrorDetailsRaw struct {
	daprd  *daprd.Daprd
	broker *broker.Broker
}

func (d *dlqErrorDetailsRaw) Setup(t *testing.T) []framework.Option {
	frameworkos.SkipWindows(t)

	appProc := app.New(t,
		app.WithHandlerFunc("/raw", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"DROP","message":"raw validation failed"}`))
		}),
	)

	d.broker = broker.New(t, broker.WithRecordPublishes())
	d.daprd = daprd.New(t, d.broker.DaprdOptions(t, "mypub",
		daprd.WithAppPort(appProc.Port()),
		daprd.WithAppProtocol("http"),
		daprd.WithFeatureEnabled(t, "PubsubDeadLetterErrorDetails"),
		daprd.WithResourceFiles(`apiVersion: dapr.io/v2alpha1
kind: Subscription
metadata:
 name: raw
spec:
 pubsubname: mypub
 topic: raw
 deadLetterTopic: deadletter-raw
 routes:
  default: /raw
 metadata:
  rawPayload: "true"
  deadLetterErrorDetails: "true"
`),
	)...)

	return []framework.Option{
		framework.WithProcesses(appProc, d.broker, d.daprd),
	}
}

func (d *dlqErrorDetailsRaw) Run(t *testing.T, ctx context.Context) {
	d.daprd.WaitUntilRunning(t, ctx)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Len(c, d.daprd.GetMetaSubscriptions(c, ctx), 1)
	}, 10*time.Second, 10*time.Millisecond)

	d.broker.PublishCloudEvents(t, ctx, "raw", "raw-1")
	req := d.broker.NextPublish(t, ctx)
	assert.Equal(t, "deadletter-raw", req.Topic)
	assert.Equal(t, "raw validation failed", req.Metadata["errordetails"])
}
