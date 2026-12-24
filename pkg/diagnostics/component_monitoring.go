package diagnostics

import (
	"context"
	"strconv"
	"sync"
	"time"

	"go.opencensus.io/stats"
	"go.opencensus.io/stats/view"
	"go.opencensus.io/tag"

	diagUtils "github.com/dapr/dapr/pkg/diagnostics/utils"
)

var (
	processStatusKey = tag.MustNewKey("process_status")
	successKey       = tag.MustNewKey("success")
	topicKey         = tag.MustNewKey("topic")
)

const (
	Delete                   = "delete"
	Get                      = "get"
	Set                      = "set"
	StateQuery               = "query"
	ConfigurationSubscribe   = "subscribe"
	ConfigurationUnsubscribe = "unsubscribe"
	StateTransaction         = "transaction"
	BulkGet                  = "bulk_get"
	BulkDelete               = "bulk_delete"
	CryptoOp                 = "crypto_op"
	JobTriggerOp             = "job_trigger_op"
)

// inFlightKey identifies one in-flight series. A struct rather than a joined
// string: component names and topics can both contain any separator we might
// pick, so joining them lets distinct pairs collide on one key.
type inFlightKey struct {
	component string
	topic     string
}

// componentMetrics holds dapr runtime metrics for components.
type componentMetrics struct {
	pubsubIngressCount          *stats.Int64Measure
	pubsubIngressLatency        *stats.Float64Measure
	bulkPubsubIngressCount      *stats.Int64Measure
	bulkPubsubEventIngressCount *stats.Int64Measure
	bulkPubsubIngressLatency    *stats.Float64Measure
	pubsubIngressInFlight       *stats.Int64Measure
	pubsubEgressCount           *stats.Int64Measure
	pubsubEgressLatency         *stats.Float64Measure
	bulkPubsubEgressCount       *stats.Int64Measure
	bulkPubsubEventEgressCount  *stats.Int64Measure
	bulkPubsubEgressLatency     *stats.Float64Measure

	inputBindingCount    *stats.Int64Measure
	inputBindingLatency  *stats.Float64Measure
	outputBindingCount   *stats.Int64Measure
	outputBindingLatency *stats.Float64Measure

	stateCount   *stats.Int64Measure
	stateLatency *stats.Float64Measure

	configurationCount   *stats.Int64Measure
	configurationLatency *stats.Float64Measure

	secretCount   *stats.Int64Measure
	secretLatency *stats.Float64Measure

	conversationCount   *stats.Int64Measure
	conversationLatency *stats.Float64Measure

	searchCount   *stats.Int64Measure
	searchLatency *stats.Float64Measure

	vectorCount   *stats.Int64Measure
	vectorLatency *stats.Float64Measure

	cryptoCount   *stats.Int64Measure
	cryptoLatency *stats.Float64Measure

	jobSuccessCount *stats.Int64Measure
	jobFailureCount *stats.Int64Measure
	jobLatency      *stats.Float64Measure

	// pubsubInFlight totals the in-flight count per component and topic.
	// Several subscriptions can share one series — two streaming connections
	// on the same topic, for instance — so each reports a delta and the sum is
	// what gets published.
	pubsubInFlight     map[inFlightKey]int64
	pubsubInFlightLock sync.Mutex

	appID     string
	enabled   bool
	namespace string
	meter     stats.Recorder
}

// newComponentMetrics returns a componentMetrics instance with default stats.
func newComponentMetrics() *componentMetrics {
	return &componentMetrics{
		pubsubIngressCount: stats.Int64(
			"component/pubsub_ingress/count",
			"The number of incoming messages arriving from the pub/sub component.",
			stats.UnitDimensionless),
		pubsubIngressLatency: stats.Float64(
			"component/pubsub_ingress/latencies",
			"The consuming app event processing latency.",
			stats.UnitMilliseconds),
		bulkPubsubIngressCount: stats.Int64(
			"component/pubsub_ingress/bulk/count",
			"The number of incoming bulk subscribe calls arriving from the bulk pub/sub component.",
			stats.UnitDimensionless),
		bulkPubsubEventIngressCount: stats.Int64(
			"component/pubsub_ingress/bulk/event_count",
			"Total number of incoming messages arriving from the bulk pub/sub component via Bulk Subscribe.",
			stats.UnitDimensionless),
		bulkPubsubIngressLatency: stats.Float64(
			"component/pubsub_ingress/bulk/latencies",
			"The consuming app event processing latency for the bulk pub/sub component.",
			stats.UnitMilliseconds),
		pubsubIngressInFlight: stats.Int64(
			"component/pubsub_ingress/in_flight",
			"The number of messages a subscription has taken in and not yet resolved.",
			stats.UnitDimensionless),
		pubsubEgressCount: stats.Int64(
			"component/pubsub_egress/count",
			"The number of outgoing messages published to the pub/sub component.",
			stats.UnitDimensionless),
		pubsubEgressLatency: stats.Float64(
			"component/pubsub_egress/latencies",
			"The latency of the response from the pub/sub component.",
			stats.UnitMilliseconds),
		bulkPubsubEgressCount: stats.Int64(
			"component/pubsub_egress/bulk/count",
			"The number of bulk publish calls to the pub/sub component.",
			stats.UnitDimensionless),
		bulkPubsubEventEgressCount: stats.Int64(
			"component/pubsub_egress/bulk/event_count",
			"The number of outgoing messages to the pub/sub component published through bulk publish API.",
			stats.UnitDimensionless),
		bulkPubsubEgressLatency: stats.Float64(
			"component/pubsub_egress/bulk/latencies",
			"The latency of the response for the bulk publish call from the pub/sub component.",
			stats.UnitMilliseconds),
		inputBindingCount: stats.Int64(
			"component/input_binding/count",
			"The number of incoming events arriving from the input binding component.",
			stats.UnitDimensionless),
		inputBindingLatency: stats.Float64(
			"component/input_binding/latencies",
			"The triggered app event processing latency.",
			stats.UnitMilliseconds),
		outputBindingCount: stats.Int64(
			"component/output_binding/count",
			"The number of operations invoked on the output binding component.",
			stats.UnitDimensionless),
		outputBindingLatency: stats.Float64(
			"component/output_binding/latencies",
			"The latency of the response from the output binding component.",
			stats.UnitMilliseconds),
		stateCount: stats.Int64(
			"component/state/count",
			"The number of operations performed on the state component.",
			stats.UnitDimensionless),
		stateLatency: stats.Float64(
			"component/state/latencies",
			"The latency of the response from the state component.",
			stats.UnitMilliseconds),
		configurationCount: stats.Int64(
			"component/configuration/count",
			"The number of operations performed on the configuration component.",
			stats.UnitDimensionless),
		configurationLatency: stats.Float64(
			"component/configuration/latencies",
			"The latency of the response from the configuration component.",
			stats.UnitMilliseconds),
		secretCount: stats.Int64(
			"component/secret/count",
			"The number of operations performed on the secret component.",
			stats.UnitDimensionless),
		secretLatency: stats.Float64(
			"component/secret/latencies",
			"The latency of the response from the secret component.",
			stats.UnitMilliseconds),
		conversationCount: stats.Int64(
			"component/conversation/count",
			"The number of operations performed on the conversation component.",
			stats.UnitDimensionless),
		conversationLatency: stats.Float64(
			"component/conversation/latencies",
			"The latency of the response from the conversation component.",
			stats.UnitMilliseconds),
		searchCount: stats.Int64(
			"component/search/count",
			"The number of operations performed on the search component.",
			stats.UnitDimensionless),
		searchLatency: stats.Float64(
			"component/search/latencies",
			"The latency of the response from the search component.",
			stats.UnitMilliseconds),
		vectorCount: stats.Int64(
			"component/vector/count",
			"The number of operations performed on the vector component.",
			stats.UnitDimensionless),
		vectorLatency: stats.Float64(
			"component/vector/latencies",
			"The latency of the response from the vector component.",
			stats.UnitMilliseconds),
		cryptoCount: stats.Int64(
			"component/crypto/count",
			"The number of operations performed on the crypto component.",
			stats.UnitDimensionless),
		cryptoLatency: stats.Float64(
			"component/crypto/latencies",
			"The latency of the response from the crypto component.",
			stats.UnitMilliseconds),
		jobSuccessCount: stats.Int64(
			"component/job/success_count",
			"The number of successful job triggers.",
			stats.UnitDimensionless,
		),
		jobFailureCount: stats.Int64(
			"component/job/failure_count",
			"The number of failed job triggers.",
			stats.UnitDimensionless,
		),
		jobLatency: stats.Float64(
			"component/job/latencies",
			"The latency of the response from the app that processed the triggered job.",
			stats.UnitMilliseconds,
		),
		pubsubInFlight: make(map[inFlightKey]int64),
	}
}

// Init registers the component metrics views.
func (c *componentMetrics) Init(meter view.Meter, appID, namespace string, latencyDistribution *view.Aggregation) error {
	c.appID = appID
	c.enabled = true
	c.namespace = namespace
	c.meter = meter

	// Start the in-flight totals from zero for the runtime being initialised.
	// A runtime inits once, before it takes any message in, so this only
	// matters when a process initialises a second runtime on these
	// package-level metrics: the second one's gauge then counts its own
	// deliveries rather than inheriting the first one's.
	c.pubsubInFlightLock.Lock()
	clear(c.pubsubInFlight)
	c.pubsubInFlightLock.Unlock()

	return meter.Register(
		diagUtils.NewMeasureView(c.pubsubIngressLatency, []tag.Key{appIDKey, componentKey, namespaceKey, processStatusKey, topicKey, statusKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.pubsubIngressCount, []tag.Key{appIDKey, componentKey, namespaceKey, processStatusKey, topicKey, statusKey}, view.Count()),
		diagUtils.NewMeasureView(c.bulkPubsubIngressLatency, []tag.Key{appIDKey, componentKey, namespaceKey, processStatusKey, topicKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.bulkPubsubIngressCount, []tag.Key{appIDKey, componentKey, namespaceKey, processStatusKey, topicKey}, view.Count()),
		diagUtils.NewMeasureView(c.bulkPubsubEventIngressCount, []tag.Key{appIDKey, componentKey, namespaceKey, processStatusKey, topicKey}, view.Count()),
		diagUtils.NewMeasureView(c.pubsubIngressInFlight, []tag.Key{appIDKey, componentKey, namespaceKey, topicKey}, view.LastValue()),
		diagUtils.NewMeasureView(c.pubsubEgressLatency, []tag.Key{appIDKey, componentKey, namespaceKey, successKey, topicKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.pubsubEgressCount, []tag.Key{appIDKey, componentKey, namespaceKey, successKey, topicKey}, view.Count()),
		diagUtils.NewMeasureView(c.bulkPubsubEgressLatency, []tag.Key{appIDKey, componentKey, namespaceKey, successKey, topicKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.bulkPubsubEgressCount, []tag.Key{appIDKey, componentKey, namespaceKey, successKey, topicKey}, view.Count()),
		diagUtils.NewMeasureView(c.inputBindingLatency, []tag.Key{appIDKey, componentKey, namespaceKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.inputBindingCount, []tag.Key{appIDKey, componentKey, namespaceKey, successKey}, view.Count()),
		diagUtils.NewMeasureView(c.outputBindingLatency, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.outputBindingCount, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, view.Count()),
		diagUtils.NewMeasureView(c.stateLatency, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.stateCount, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, view.Count()),
		diagUtils.NewMeasureView(c.configurationLatency, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.configurationCount, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, view.Count()),
		diagUtils.NewMeasureView(c.secretLatency, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.secretCount, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, view.Count()),
		diagUtils.NewMeasureView(c.conversationLatency, []tag.Key{appIDKey, componentKey, namespaceKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.conversationCount, []tag.Key{appIDKey, componentKey, namespaceKey, successKey}, view.Count()),
		diagUtils.NewMeasureView(c.searchLatency, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.searchCount, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, view.Count()),
		diagUtils.NewMeasureView(c.vectorLatency, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.vectorCount, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, view.Count()),
		diagUtils.NewMeasureView(c.cryptoLatency, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.cryptoCount, []tag.Key{appIDKey, componentKey, namespaceKey, operationKey, successKey}, view.Count()),
		diagUtils.NewMeasureView(c.jobLatency, []tag.Key{appIDKey, namespaceKey, operationKey, successKey}, latencyDistribution),
		diagUtils.NewMeasureView(c.jobSuccessCount, []tag.Key{appIDKey, namespaceKey, operationKey}, view.Count()),
		diagUtils.NewMeasureView(c.jobFailureCount, []tag.Key{appIDKey, namespaceKey, operationKey}, view.Count()),
	)
}

// PubsubIngressEvent records the metrics for a pub/sub ingress event.
func (c *componentMetrics) PubsubIngressEvent(ctx context.Context, component, processStatus, status, topic string, elapsed float64) {
	if c.enabled {
		if status == "" {
			status = processStatus
		}
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.pubsubIngressCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, processStatusKey, processStatus, statusKey, status, topicKey, topic)...),
			stats.WithMeasurements(c.pubsubIngressCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.pubsubIngressLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, processStatusKey, processStatus, statusKey, status, topicKey, topic)...),
				stats.WithMeasurements(c.pubsubIngressLatency.M(elapsed)))
		}
	}
}

// PubsubIngressInFlight adjusts the number of messages a subscription has
// taken in and not yet resolved, by delta, and publishes the new total for the
// component and topic. Callers report deltas rather than their own totals
// because more than one subscription can share a series; the lock keeps the
// published value in step with the running total.
func (c *componentMetrics) PubsubIngressInFlight(ctx context.Context, component, topic string, delta int64) {
	if c.enabled {
		c.pubsubInFlightLock.Lock()
		defer c.pubsubInFlightLock.Unlock()

		// Key on the labels as they will be exported: configured metric
		// rules can rewrite two topics onto one label, and those deltas
		// belong to the one series they end up in. WithTags normalises the
		// raw values again below, so each label is rewritten exactly once
		// either way.
		name := c.pubsubIngressInFlight.Name()
		key := inFlightKey{
			component: diagUtils.NormalizeTagValue(name, componentKey, component),
			topic:     diagUtils.NormalizeTagValue(name, topicKey, topic),
		}
		c.pubsubInFlight[key] += delta

		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(name, appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, topicKey, topic)...),
			stats.WithMeasurements(c.pubsubIngressInFlight.M(c.pubsubInFlight[key])))
	}
}

// BulkPubsubIngressEvent records the metrics for a bulk pub/sub ingress event.
func (c *componentMetrics) BulkPubsubIngressEvent(ctx context.Context, component, topic string, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.bulkPubsubIngressCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, topicKey, topic)...),
			stats.WithMeasurements(c.bulkPubsubIngressCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.bulkPubsubIngressLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, topicKey, topic)...),
				stats.WithMeasurements(c.bulkPubsubIngressLatency.M(elapsed)))
		}
	}
}

// BulkPubsubIngressEventEntries records the metrics for entries inside a bulk pub/sub ingress event.
func (c *componentMetrics) BulkPubsubIngressEventEntries(ctx context.Context, component, topic string, processStatus string, eventCount int64) {
	if c.enabled && eventCount > 0 {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.bulkPubsubEventIngressCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, processStatusKey, processStatus, topicKey, topic)...),
			stats.WithMeasurements(c.bulkPubsubEventIngressCount.M(eventCount)))
	}
}

// BulkPubsubEgressEvent records the metris for a pub/sub egress event.
// eventCount if greater than zero implies successful publish of few/all events in the bulk publish call
func (c *componentMetrics) BulkPubsubEgressEvent(ctx context.Context, component, topic string, success bool, eventCount int64, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.bulkPubsubEgressCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, successKey, strconv.FormatBool(success), topicKey, topic)...),
			stats.WithMeasurements(c.bulkPubsubEgressCount.M(1)))
		if eventCount > 0 {
			// There is at leaset one success in the bulk publish call even if overall success of the call might be a failure
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.bulkPubsubEventEgressCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, successKey, true, topicKey, topic)...),
				stats.WithMeasurements(c.bulkPubsubEventEgressCount.M(eventCount)))
		}
		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.bulkPubsubEgressLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, successKey, strconv.FormatBool(success), topicKey, topic)...),
				stats.WithMeasurements(c.bulkPubsubEgressLatency.M(elapsed)))
		}
	}
}

// PubsubEgressEvent records the metris for a pub/sub egress event.
func (c *componentMetrics) PubsubEgressEvent(ctx context.Context, component, topic string, success bool, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.pubsubEgressCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, successKey, strconv.FormatBool(success), topicKey, topic)...),
			stats.WithMeasurements(c.pubsubEgressCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.pubsubEgressLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, successKey, strconv.FormatBool(success), topicKey, topic)...),
				stats.WithMeasurements(c.pubsubEgressLatency.M(elapsed)))
		}
	}
}

// InputBindingEvent records the metrics for an input binding event.
func (c *componentMetrics) InputBindingEvent(ctx context.Context, component string, success bool, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.inputBindingCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, successKey, strconv.FormatBool(success))...),
			stats.WithMeasurements(c.inputBindingCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.inputBindingLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, successKey, strconv.FormatBool(success))...),
				stats.WithMeasurements(c.inputBindingLatency.M(elapsed)))
		}
	}
}

// OutputBindingEvent records the metrics for an output binding event.
func (c *componentMetrics) OutputBindingEvent(ctx context.Context, component, operation string, success bool, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.outputBindingCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
			stats.WithMeasurements(c.outputBindingCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.outputBindingLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
				stats.WithMeasurements(c.outputBindingLatency.M(elapsed)))
		}
	}
}

// StateInvoked records the metrics for a state event.
func (c *componentMetrics) StateInvoked(ctx context.Context, component, operation string, success bool, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.stateCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
			stats.WithMeasurements(c.stateCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.stateLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
				stats.WithMeasurements(c.stateLatency.M(elapsed)))
		}
	}
}

// ConfigurationInvoked records the metrics for a configuration event.
func (c *componentMetrics) ConfigurationInvoked(ctx context.Context, component, operation string, success bool, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.configurationCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
			stats.WithMeasurements(c.configurationCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.configurationLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
				stats.WithMeasurements(c.configurationLatency.M(elapsed)))
		}
	}
}

// SecretInvoked records the metrics for a secret event.
func (c *componentMetrics) ConversationInvoked(ctx context.Context, component string, success bool, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.conversationCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, successKey, strconv.FormatBool(success))...),
			stats.WithMeasurements(c.conversationCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.conversationLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, successKey, strconv.FormatBool(success))...),
				stats.WithMeasurements(c.conversationLatency.M(elapsed)))
		}
	}
}

// SecretInvoked records the metrics for a secret event.
func (c *componentMetrics) SecretInvoked(ctx context.Context, component, operation string, success bool, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.secretCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
			stats.WithMeasurements(c.secretCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.secretLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
				stats.WithMeasurements(c.secretLatency.M(elapsed)))
		}
	}
}

// SearchInvoked records the metrics for a search event.
func (c *componentMetrics) SearchInvoked(ctx context.Context, component, operation string, success bool, elapsed float64) {
	c.recordOperation(ctx, c.searchCount, c.searchLatency, component, operation, success, elapsed)
}

// VectorInvoked records the metrics for a vector event.
func (c *componentMetrics) VectorInvoked(ctx context.Context, component, operation string, success bool, elapsed float64) {
	c.recordOperation(ctx, c.vectorCount, c.vectorLatency, component, operation, success, elapsed)
}

func (c *componentMetrics) recordOperation(ctx context.Context, count *stats.Int64Measure, latency *stats.Float64Measure, component, operation string, success bool, elapsed float64) {
	if !c.enabled {
		return
	}
	stats.RecordWithOptions(
		ctx,
		stats.WithRecorder(c.meter),
		stats.WithTags(diagUtils.WithTags(count.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
		stats.WithMeasurements(count.M(1)))

	if elapsed > 0 {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(latency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
			stats.WithMeasurements(latency.M(elapsed)))
	}
}

// CryptoInvoked records the metrics for a crypto event.
func (c *componentMetrics) CryptoInvoked(ctx context.Context, component, operation string, success bool, elapsed float64) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(c.cryptoCount.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
			stats.WithMeasurements(c.cryptoCount.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.cryptoLatency.Name(), appIDKey, c.appID, componentKey, component, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
				stats.WithMeasurements(c.cryptoLatency.M(elapsed)))
		}
	}
}

// JobTriggeredSuccess records the metrics for a job execution success event.
func (c *componentMetrics) JobTriggeredSuccess(ctx context.Context, operation string, elapsed float64) {
	c.jobTriggered(ctx, operation, true, elapsed, c.jobSuccessCount)
}

// JobTriggeredFailure records the metrics for a job execution failure event.
func (c *componentMetrics) JobTriggeredFailure(ctx context.Context, operation string, elapsed float64) {
	c.jobTriggered(ctx, operation, false, elapsed, c.jobFailureCount)
}

func (c *componentMetrics) jobTriggered(ctx context.Context, operation string, success bool, elapsed float64, countMeasure *stats.Int64Measure) {
	if c.enabled {
		stats.RecordWithOptions(
			ctx,
			stats.WithRecorder(c.meter),
			stats.WithTags(diagUtils.WithTags(countMeasure.Name(), appIDKey, c.appID, namespaceKey, c.namespace, operationKey, operation)...),
			stats.WithMeasurements(countMeasure.M(1)))

		if elapsed > 0 {
			stats.RecordWithOptions(
				ctx,
				stats.WithRecorder(c.meter),
				stats.WithTags(diagUtils.WithTags(c.jobLatency.Name(), appIDKey, c.appID, namespaceKey, c.namespace, operationKey, operation, successKey, strconv.FormatBool(success))...),
				stats.WithMeasurements(c.jobLatency.M(elapsed)))
		}
	}
}

// ElapsedSince returns the elapsed duration since start in milliseconds,
// including fractional milliseconds.
func ElapsedSince(start time.Time) float64 {
	return durationInMilliseconds(time.Since(start))
}

func durationInMilliseconds(duration time.Duration) float64 {
	return float64(duration) / float64(time.Millisecond)
}
