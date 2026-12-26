package diagnostics

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opencensus.io/stats/view"

	"github.com/dapr/dapr/pkg/config"
)

const (
	componentName = "test"
)

func componentsMetrics() (*componentMetrics, view.Meter) {
	c := newComponentMetrics()
	meter := view.NewMeter()
	meter.Start()
	_ = c.Init(meter, "test", "default", config.LoadDefaultConfiguration().GetMetricsSpec().GetLatencyDistribution(log))

	return c, meter
}

func TestPubSub(t *testing.T) {
	t.Run("record drop by app or sidecar", func(t *testing.T) {
		// Clean up any existing views before starting
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.PubsubIngressEvent(t.Context(), componentName, "drop", "success", "A", 1)
		c.PubsubIngressEvent(t.Context(), componentName, "drop", "drop", "A", 1)

		viewData, err := meter.RetrieveData("component/pubsub_ingress/count")
		if err != nil {
			t.Fatalf("Failed to retrieve view data: %v", err)
		}
		if len(viewData) == 0 {
			t.Fatal("No view data found - metrics may not be registered properly")
		}
		v := meter.Find("component/pubsub_ingress/count")

		allTagsPresent(t, v, viewData[0].Tags)

		assert.Len(t, viewData, 2)
		assert.Equal(t, int64(1), viewData[0].Data.(*view.CountData).Value)
		assert.Equal(t, int64(1), viewData[1].Data.(*view.CountData).Value)
	})

	t.Run("record ingress count", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.PubsubIngressEvent(t.Context(), componentName, "retry", "retry", "A", 0)

		viewData, _ := meter.RetrieveData("component/pubsub_ingress/count")
		v := meter.Find("component/pubsub_ingress/count")

		allTagsPresent(t, v, viewData[0].Tags)
	})

	t.Run("record ingress latency", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.PubsubIngressEvent(t.Context(), componentName, "retry", "", "A", 1)

		viewData, _ := meter.RetrieveData("component/pubsub_ingress/latencies")
		v := meter.Find("component/pubsub_ingress/latencies")

		allTagsPresent(t, v, viewData[0].Tags)

		assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
	})

	t.Run("record egress latency", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.PubsubEgressEvent(t.Context(), componentName, "A", true, 1)

		viewData, _ := meter.RetrieveData("component/pubsub_egress/latencies")
		v := meter.Find("component/pubsub_egress/latencies")

		allTagsPresent(t, v, viewData[0].Tags)

		assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
	})
}

func TestBulkPubsubEgressEventCount(t *testing.T) {
	c, meter := componentsMetrics()
	t.Cleanup(meter.Stop)

	ctx := t.Context()
	c.BulkPubsubEgressEvent(ctx, componentName, "orders", true, 50, 1)
	c.BulkPubsubEgressEvent(ctx, componentName, "orders", true, 9, 1)
	c.BulkPubsubEgressEvent(ctx, componentName, "orders", false, 7, 1)
	c.BulkPubsubEgressEvent(ctx, componentName, "orders", false, 0, 1)
	c.BulkPubsubEgressEvent(ctx, componentName, "invoices", true, 3, 1)
	c.BulkPubsubEgressEvent(ctx, "other", "orders", true, 11, 1)
	c.BulkPubsubEgressEvent(ctx, componentName, "no-success", false, 0, 1)
	c.PubsubEgressEvent(ctx, componentName, "orders", true, 1)

	type labels struct {
		component, topic, success string
	}
	readLabels := func(row *view.Row) labels {
		t.Helper()
		tags := make(map[string]string, len(row.Tags))
		for _, tag := range row.Tags {
			tags[tag.Key.Name()] = tag.Value
		}
		require.Equal(t, "test", tags["app_id"])
		require.Equal(t, "default", tags["namespace"])
		return labels{component: tags["component"], topic: tags["topic"], success: tags["success"]}
	}

	batches, err := meter.RetrieveData("component/pubsub_egress/bulk/count")
	require.NoError(t, err)
	batchCounts := make(map[labels]int64, len(batches))
	for _, row := range batches {
		batchCounts[readLabels(row)] = row.Data.(*view.CountData).Value
	}
	assert.Equal(t, map[labels]int64{
		{componentName, "orders", "true"}:      2,
		{componentName, "orders", "false"}:     2,
		{componentName, "invoices", "true"}:    1,
		{"other", "orders", "true"}:            1,
		{componentName, "no-success", "false"}: 1,
	}, batchCounts)

	single, err := meter.RetrieveData("component/pubsub_egress/count")
	require.NoError(t, err)
	require.Len(t, single, 1)
	assert.Equal(t, labels{componentName, "orders", "true"}, readLabels(single[0]))
	assert.Equal(t, int64(1), single[0].Data.(*view.CountData).Value)

	events, err := meter.RetrieveData("component/pubsub_egress/bulk/event_count")
	require.NoError(t, err)
	eventCounts := make(map[labels]float64, len(events))
	for _, row := range events {
		eventCounts[readLabels(row)] = row.Data.(*view.SumData).Value
	}
	assert.Equal(t, map[labels]float64{
		{componentName, "orders", "true"}:   66,
		{componentName, "invoices", "true"}: 3,
		{"other", "orders", "true"}:         11,
	}, eventCounts)
}

func TestBindings(t *testing.T) {
	t.Run("record input binding count", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.InputBindingEvent(t.Context(), componentName, false, 0)

		viewData, _ := meter.RetrieveData("component/input_binding/count")
		v := meter.Find("component/input_binding/count")

		allTagsPresent(t, v, viewData[0].Tags)
	})

	t.Run("record input binding latency", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.InputBindingEvent(t.Context(), componentName, false, 1)

		viewData, _ := meter.RetrieveData("component/input_binding/latencies")
		v := meter.Find("component/input_binding/count")

		allTagsPresent(t, v, viewData[0].Tags)

		assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
	})

	t.Run("record output binding count", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.OutputBindingEvent(t.Context(), componentName, "set", false, 0)

		viewData, _ := meter.RetrieveData("component/output_binding/count")
		v := meter.Find("component/input_binding/count")

		allTagsPresent(t, v, viewData[0].Tags)
	})

	t.Run("record output binding latency", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.OutputBindingEvent(t.Context(), componentName, "set", false, 1)

		viewData, _ := meter.RetrieveData("component/output_binding/latencies")
		v := meter.Find("component/output_binding/latencies")

		allTagsPresent(t, v, viewData[0].Tags)

		assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
	})
}

func TestState(t *testing.T) {
	t.Run("record state count", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.StateInvoked(t.Context(), componentName, "get", false, 0)

		viewData, _ := meter.RetrieveData("component/state/count")
		v := meter.Find("component/state/count")

		allTagsPresent(t, v, viewData[0].Tags)
	})

	t.Run("record state latency", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.StateInvoked(t.Context(), componentName, "get", false, 1)

		viewData, _ := meter.RetrieveData("component/state/latencies")
		v := meter.Find("component/state/latencies")

		allTagsPresent(t, v, viewData[0].Tags)
		assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
	})
}

func TestConfiguration(t *testing.T) {
	t.Run("record configuration count", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.ConfigurationInvoked(t.Context(), componentName, "get", false, 0)

		viewData, _ := meter.RetrieveData("component/configuration/count")
		v := meter.Find("component/configuration/count")

		allTagsPresent(t, v, viewData[0].Tags)
	})

	t.Run("record configuration latency", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.ConfigurationInvoked(t.Context(), componentName, "get", false, 1)

		viewData, _ := meter.RetrieveData("component/configuration/latencies")
		v := meter.Find("component/configuration/latencies")

		allTagsPresent(t, v, viewData[0].Tags)

		assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
	})
}

func TestSecrets(t *testing.T) {
	t.Run("record secret count", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})
		c.SecretInvoked(t.Context(), componentName, "get", false, 0)
		viewData, _ := meter.RetrieveData("component/secret/count")
		v := meter.Find("component/secret/count")
		allTagsPresent(t, v, viewData[0].Tags)
	})

	t.Run("record secret latency", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})
		c.SecretInvoked(t.Context(), componentName, "get", false, 1)
		viewData, _ := meter.RetrieveData("component/secret/latencies")
		v := meter.Find("component/secret/latencies")
		allTagsPresent(t, v, viewData[0].Tags)
		assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
	})
}

func TestSearchAndVector(t *testing.T) {
	for name, invoke := range map[string]func(c *componentMetrics, elapsed float64){
		"search": func(c *componentMetrics, elapsed float64) {
			c.SearchInvoked(t.Context(), componentName, "search", false, elapsed)
		},
		"vector": func(c *componentMetrics, elapsed float64) {
			c.VectorInvoked(t.Context(), componentName, "query", false, elapsed)
		},
	} {
		t.Run("record "+name+" count", func(t *testing.T) {
			c, meter := componentsMetrics()
			t.Cleanup(func() {
				meter.Stop()
			})
			invoke(c, 0)
			viewData, _ := meter.RetrieveData("component/" + name + "/count")
			v := meter.Find("component/" + name + "/count")
			allTagsPresent(t, v, viewData[0].Tags)
		})

		t.Run("record "+name+" latency", func(t *testing.T) {
			c, meter := componentsMetrics()
			t.Cleanup(func() {
				meter.Stop()
			})
			invoke(c, 1)
			viewData, _ := meter.RetrieveData("component/" + name + "/latencies")
			v := meter.Find("component/" + name + "/latencies")
			allTagsPresent(t, v, viewData[0].Tags)
			assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
		})
	}
}

func TestConversation(t *testing.T) {
	t.Run("record conversation count", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})
		c.ConversationInvoked(t.Context(), componentName, false, 0)
		viewData, _ := meter.RetrieveData("component/conversation/count")
		v := meter.Find("component/conversation/count")
		allTagsPresent(t, v, viewData[0].Tags)
	})

	t.Run("record conversation latency", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})
		c.ConversationInvoked(t.Context(), componentName, false, 1)
		viewData, _ := meter.RetrieveData("component/conversation/latencies")
		v := meter.Find("component/conversation/latencies")
		allTagsPresent(t, v, viewData[0].Tags)
		assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
	})
}

func TestJob(t *testing.T) {
	t.Run("record job success count", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})
		c.JobTriggeredSuccess(t.Context(), "job_trigger_op", 0)
		viewData, _ := meter.RetrieveData("component/job/success_count")
		v := meter.Find("component/job/success_count")
		allTagsPresent(t, v, viewData[0].Tags)
	})

	t.Run("record job failure count", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})
		c.JobTriggeredFailure(t.Context(), "job_trigger_op", 0)
		viewData, _ := meter.RetrieveData("component/job/failure_count")
		v := meter.Find("component/job/failure_count")
		allTagsPresent(t, v, viewData[0].Tags)
	})

	t.Run("record job latency", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})
		c.JobTriggeredSuccess(t.Context(), "job_trigger_op", 1)
		viewData, _ := meter.RetrieveData("component/job/latencies")
		v := meter.Find("component/job/latencies")
		allTagsPresent(t, v, viewData[0].Tags)
		assert.InEpsilon(t, 1, viewData[0].Data.(*view.DistributionData).Min, 0)
	})
}

func TestComponentMetricsInit(t *testing.T) {
	c, meter := componentsMetrics()
	t.Cleanup(func() {
		meter.Stop()
	})
	assert.True(t, c.enabled)
	assert.Equal(t, "test", c.appID)
	assert.Equal(t, "default", c.namespace)
}

func TestElapsedSince(t *testing.T) {
	start := time.Now()
	time.Sleep(time.Second)

	elapsed := ElapsedSince(start)
	assert.GreaterOrEqual(t, elapsed, float64(1000))
}

func TestDurationInMilliseconds(t *testing.T) {
	tests := []struct {
		name     string
		duration time.Duration
		expected float64
	}{
		{
			name:     "sub-millisecond",
			duration: 500 * time.Microsecond,
			expected: 0.5,
		},
		{
			name:     "multiple milliseconds",
			duration: 1500 * time.Microsecond,
			expected: 1.5,
		},
		{
			name:     "zero",
			duration: 0,
			expected: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.InDelta(t, test.expected, durationInMilliseconds(test.duration), 1e-9)
		})
	}
}
