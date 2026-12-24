package diagnostics

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opencensus.io/stats/view"

	"github.com/dapr/dapr/pkg/config"
	diagUtils "github.com/dapr/dapr/pkg/diagnostics/utils"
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

	t.Run("record in-flight as a gauge", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.PubsubIngressInFlight(t.Context(), componentName, "A", 3)
		c.PubsubIngressInFlight(t.Context(), componentName, "A", -1)

		viewData, err := meter.RetrieveData("component/pubsub_ingress/in_flight")
		require.NoError(t, err)
		require.Len(t, viewData, 1)

		v := meter.Find("component/pubsub_ingress/in_flight")
		allTagsPresent(t, v, viewData[0].Tags)

		// Callers report deltas; the published value is the running total.
		assert.InDelta(t, float64(2), viewData[0].Data.(*view.LastValueData).Value, 0)
	})

	t.Run("in-flight sums callers sharing one series", func(t *testing.T) {
		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		// Two subscriptions on the same component and topic, one delivery
		// each: the series must read 2, not whichever reported last.
		c.PubsubIngressInFlight(t.Context(), componentName, "A", 1)
		c.PubsubIngressInFlight(t.Context(), componentName, "A", 1)
		// A third, on another topic, must not be folded in.
		c.PubsubIngressInFlight(t.Context(), componentName, "B", 1)

		valueFor := func(t *testing.T, topic string) float64 {
			t.Helper()

			viewData, err := meter.RetrieveData("component/pubsub_ingress/in_flight")
			require.NoError(t, err)
			for _, row := range viewData {
				for _, tg := range row.Tags {
					if tg.Key == topicKey && tg.Value == topic {
						return row.Data.(*view.LastValueData).Value
					}
				}
			}
			t.Fatalf("no in-flight series for topic %q", topic)
			return 0
		}

		assert.InDelta(t, float64(2), valueFor(t, "A"), 0)
		assert.InDelta(t, float64(1), valueFor(t, "B"), 0)

		// One of the two finishing leaves the other's delivery counted.
		c.PubsubIngressInFlight(t.Context(), componentName, "A", -1)
		assert.InDelta(t, float64(1), valueFor(t, "A"), 0)
	})

	t.Run("in-flight sums topics that rules rewrite onto one label", func(t *testing.T) {
		// Two topics collapsed onto one exported label must sum into the one
		// series they land in, not keep separate totals under their raw names.
		require.NoError(t, diagUtils.CreateRulesMap([]config.MetricsRule{{
			Name: "component/pubsub_ingress/in_flight",
			Labels: []config.MetricLabel{{
				Name:  topicKey.Name(),
				Regex: map[string]string{"orders": "orders-.+"},
			}},
		}}))
		t.Cleanup(func() {
			require.NoError(t, diagUtils.CreateRulesMap(nil))
		})

		c, meter := componentsMetrics()
		t.Cleanup(func() {
			meter.Stop()
		})

		c.PubsubIngressInFlight(t.Context(), componentName, "orders-eu", 1)
		c.PubsubIngressInFlight(t.Context(), componentName, "orders-us", 1)

		viewData, err := meter.RetrieveData("component/pubsub_ingress/in_flight")
		require.NoError(t, err)
		require.Len(t, viewData, 1, "both topics should export as one series")
		assert.InDelta(t, float64(2), viewData[0].Data.(*view.LastValueData).Value, 0)

		// One of them finishing must not clear the other.
		c.PubsubIngressInFlight(t.Context(), componentName, "orders-eu", -1)
		viewData, err = meter.RetrieveData("component/pubsub_ingress/in_flight")
		require.NoError(t, err)
		assert.InDelta(t, float64(1), viewData[0].Data.(*view.LastValueData).Value, 0)
	})

	t.Run("in-flight starts from zero for a newly initialised runtime", func(t *testing.T) {
		c := newComponentMetrics()
		first := view.NewMeter()
		first.Start()
		t.Cleanup(first.Stop)
		require.NoError(t, c.Init(first, "first", "default", config.LoadDefaultConfiguration().GetMetricsSpec().GetLatencyDistribution(log)))

		c.PubsubIngressInFlight(t.Context(), componentName, "A", 1)

		// A second runtime on the same package-level metrics must count its
		// own deliveries, not carry over the first runtime's total.
		second := view.NewMeter()
		second.Start()
		t.Cleanup(second.Stop)
		require.NoError(t, c.Init(second, "second", "default", config.LoadDefaultConfiguration().GetMetricsSpec().GetLatencyDistribution(log)))

		c.PubsubIngressInFlight(t.Context(), componentName, "A", 1)

		viewData, err := second.RetrieveData("component/pubsub_ingress/in_flight")
		require.NoError(t, err)
		require.Len(t, viewData, 1)
		assert.InDelta(t, float64(1), viewData[0].Data.(*view.LastValueData).Value, 0)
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
