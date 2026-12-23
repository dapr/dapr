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

package pubsub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dapr/components-contrib/metadata"
	contribpubsub "github.com/dapr/components-contrib/pubsub"
	"github.com/dapr/dapr/pkg/config"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/kit/logger"
)

const (
	// DeadLetterErrorDetailsMetadataKey enables attaching app error details to
	// dead-letter publishes when the PubsubDeadLetterErrorDetails feature is on.
	DeadLetterErrorDetailsMetadataKey = "deadLetterErrorDetails"
	// DeadLetterErrorDetailsMaxLenMetadataKey optionally overrides the max
	// number of bytes persisted for error details (default 1024).
	DeadLetterErrorDetailsMaxLenMetadataKey = "deadLetterErrorDetailsMaxLen"
	// DefaultDeadLetterErrorDetailsMaxLen is the default truncation limit.
	DefaultDeadLetterErrorDetailsMaxLen = 1024
	// MaxDeadLetterErrorDetailsMaxLen caps subscription-configured max lengths.
	MaxDeadLetterErrorDetailsMaxLen = 64 * 1024
	// MaxDeadLetterErrorDetailsMetadataMaxLen caps details written as publish
	// metadata / broker / HTTP headers. Proxies such as nginx limit a whole
	// header line, name included, to 8 KiB, and grpc-java limits all incoming
	// metadata together to 8 KiB.
	MaxDeadLetterErrorDetailsMetadataMaxLen = 4 * 1024

	// CloudEventErrorDetailsField is the CloudEvent extension attribute used
	// when republishing a dead-letter message that is a structured CloudEvent.
	CloudEventErrorDetailsField = "errordetails"
	// BinaryCloudEventErrorDetailsMetadataKey is the publish metadata key used
	// for binary-mode CloudEvents (attributes arrive as ce_* headers).
	BinaryCloudEventErrorDetailsMetadataKey = "ce_errordetails"
	// RawErrorMetadataKey is the publish metadata/header key used for raw
	// payloads and non-CloudEvent JSON. The name avoids underscores so
	// proxies that drop underscore headers (nginx, gunicorn defaults) still
	// deliver it to the app.
	RawErrorMetadataKey = "errordetails"

	truncatedSuffix = "...[truncated]"
)

var (
	deadLetterLog    = logger.NewLogger("dapr.runtime.pubsub.deadletter")
	errNotCloudEvent = errors.New("payload is not a CloudEvent")
)

// DeadLetterErrorDetailsConfig controls whether and how app error details are
// attached when publishing to a dead-letter topic.
type DeadLetterErrorDetailsConfig struct {
	Enabled    bool
	MaxLen     int
	RawPayload bool
}

// DeadLetterErrorDetailsConfigFromMetadata returns the DLQ error-details
// configuration. Both the preview feature flag and subscription metadata
// deadLetterErrorDetails=true must be set for Enabled to be true. Warnings
// include pubsubName and topic so operators can find the subscription.
func DeadLetterErrorDetailsConfigFromMetadata(meta map[string]string, featureEnabled bool, pubsubName, topic string) DeadLetterErrorDetailsConfig {
	cfg := DeadLetterErrorDetailsConfig{
		MaxLen: DefaultDeadLetterErrorDetailsMaxLen,
	}
	cfg.RawPayload, _ = metadata.IsRawPayload(meta)

	val := meta[DeadLetterErrorDetailsMetadataKey]
	if val == "" {
		return cfg
	}

	enabled, err := strconv.ParseBool(val)
	switch {
	case err != nil:
		deadLetterLog.Warnf("pubsub %q topic %q: invalid %s value %q: %v",
			pubsubName, topic, DeadLetterErrorDetailsMetadataKey, val, err)
		return cfg
	case !enabled:
		return cfg
	case !featureEnabled:
		deadLetterLog.Warnf("pubsub %q topic %q: %s=true needs the %s preview feature; error details will not be attached to dead-letter messages",
			pubsubName, topic, DeadLetterErrorDetailsMetadataKey, config.PubsubDeadLetterErrorDetails)
		return cfg
	}
	cfg.Enabled = true

	if maxVal, ok := meta[DeadLetterErrorDetailsMaxLenMetadataKey]; ok && maxVal != "" {
		maxLen, err := strconv.Atoi(maxVal)
		if err != nil || maxLen <= 0 {
			deadLetterLog.Warnf("pubsub %q topic %q: invalid %s value %q: using default %d",
				pubsubName, topic, DeadLetterErrorDetailsMaxLenMetadataKey, maxVal, DefaultDeadLetterErrorDetailsMaxLen)
		} else if maxLen > MaxDeadLetterErrorDetailsMaxLen {
			deadLetterLog.Warnf("pubsub %q topic %q: %s value %d exceeds maximum %d; capping",
				pubsubName, topic, DeadLetterErrorDetailsMaxLenMetadataKey, maxLen, MaxDeadLetterErrorDetailsMaxLen)
			cfg.MaxLen = MaxDeadLetterErrorDetailsMaxLen
		} else {
			cfg.MaxLen = maxLen
		}
	}

	return cfg
}

// TruncateErrorDetails truncates details to maxLen bytes and appends a marker
// when it truncates. A non-positive maxLen uses the default. When maxLen is not
// greater than the marker length, the result has no marker. Truncation cuts at
// a UTF-8 rune boundary.
func TruncateErrorDetails(details string, maxLen int) string {
	if details == "" {
		return ""
	}
	if maxLen <= 0 {
		maxLen = DefaultDeadLetterErrorDetailsMaxLen
	}
	if len(details) <= maxLen {
		return details
	}
	cut := maxLen
	if maxLen > len(truncatedSuffix) {
		cut = maxLen - len(truncatedSuffix)
	}
	for cut > 0 && !utf8.RuneStart(details[cut]) {
		cut--
	}
	if maxLen <= len(truncatedSuffix) {
		return details[:cut]
	}
	return details[:cut] + truncatedSuffix
}

// EnrichDeadLetterRequest attaches error details to a dead-letter publish
// request when configured. It reports whether the request was changed.
//
// binaryCloudEvent should match how the subscription classified the inbound
// message (including content-type from metadata when ContentType is unset).
// Bulk callers should pass false and rely on the structured-CloudEvent check.
func EnrichDeadLetterRequest(req *contribpubsub.PublishRequest, details string, cfg DeadLetterErrorDetailsConfig, binaryCloudEvent bool) bool {
	if req == nil {
		return false
	}
	applied, err := enrichDeadLetter(&req.Metadata, &req.Data, details, cfg, binaryCloudEvent)
	if err != nil {
		deadLetterLog.Warnf("failed to attach errordetails to dead-letter CloudEvent: %v", err)
	}
	return applied
}

// PublishDeadLetter enriches req with details and publishes it through
// publish. If enrichment changed the request and the enriched publish fails,
// the original request may be published once more without details (see
// ShouldRetryWithoutDetails). A failure caused by the details, for example a
// size or encoding limit on the broker, must not drop a message that would
// otherwise reach the dead-letter topic.
func PublishDeadLetter(ctx context.Context, req *contribpubsub.PublishRequest, details string, cfg DeadLetterErrorDetailsConfig, binaryCloudEvent bool,
	publish func(context.Context, *contribpubsub.PublishRequest) error,
) error {
	orig := *req
	if !EnrichDeadLetterRequest(req, details, cfg, binaryCloudEvent) {
		return publish(ctx, req)
	}

	enrichedCtx, cancel := EnrichedPublishContext(ctx)
	err := publish(enrichedCtx, req)
	retry := err != nil && ShouldRetryWithoutDetails(ctx, enrichedCtx, err)
	cancel()
	if err == nil {
		return nil
	}
	if !retry {
		return err
	}
	deadLetterLog.Warnf("failed to publish dead-letter message with error details, retrying without details: %v", err)
	return publish(ctx, &orig)
}

// EnrichedPublishContext returns the context for a dead-letter publish that
// carries error details. When ctx has a deadline, the enriched publish may use
// half of the time left, so the publish without details keeps the other half.
// The caller must call the returned cancel function.
func EnrichedPublishContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, time.Now().Add(time.Until(deadline)/2))
}

// ShouldRetryWithoutDetails reports whether a dead-letter publish with error
// details that failed with err should be sent again without them. parent is
// the publish context and enrichedCtx the context the enriched publish used.
//
// The retry is sent when the enriched publish used up its share of the
// deadline, which covers an outbound retry policy still retrying a rejected
// message. That publish may still have landed when its context ended, so a
// duplicate without details is possible in that case. Otherwise the retry is
// sent only when the error is not a timeout, an open circuit breaker, an
// unknown topic, or a forbidden publish.
func ShouldRetryWithoutDetails(parent, enrichedCtx context.Context, err error) bool {
	if parent.Err() != nil {
		return false
	}
	if enrichedCtx.Err() != nil {
		return true
	}
	return canPublishWithoutDetails(err)
}

func canPublishWithoutDetails(err error) bool {
	if resiliency.IsTimeoutExeceeded(err) || resiliency.IsCircuitBreakerError(err) {
		return false
	}
	var notFound NotFoundError
	var notAllowed NotAllowedError
	return !errors.As(err, &notFound) && !errors.As(err, &notAllowed)
}

// EnrichDeadLetterBulkEntry attaches error details to a single bulk-publish
// entry destined for a dead-letter topic. Bulk delivery always treats entries
// as structured CloudEvents, so binary content-type is not used here. It
// reports whether the entry was changed.
func EnrichDeadLetterBulkEntry(entry *contribpubsub.BulkMessageEntry, details string, cfg DeadLetterErrorDetailsConfig) bool {
	if entry == nil {
		return false
	}
	applied, err := enrichDeadLetter(&entry.Metadata, &entry.Event, details, cfg, false)
	if err != nil {
		deadLetterLog.Warnf("failed to attach errordetails to dead-letter CloudEvent entry %s: %v", entry.EntryId, err)
	}
	return applied
}

func enrichDeadLetter(meta *map[string]string, data *[]byte, details string, cfg DeadLetterErrorDetailsConfig, binaryCloudEvent bool) (bool, error) {
	if !cfg.Enabled || details == "" {
		return false, nil
	}

	if cfg.RawPayload || binaryCloudEvent {
		return true, setEscapedMetadataDetails(meta, details, cfg, metadataKeyFor(cfg.RawPayload))
	}

	normalized := strings.ToValidUTF8(details, string(utf8.RuneError))
	normalized = TruncateErrorDetails(normalized, cfg.MaxLen)
	enriched, err := enrichCloudEventData(*data, normalized)
	if errors.Is(err, errNotCloudEvent) {
		// JSON that is not a CloudEvent must not gain an errordetails field.
		return true, setEscapedMetadataDetails(meta, details, cfg, RawErrorMetadataKey)
	}
	if err != nil {
		return false, err
	}
	*data = enriched
	return true, nil
}

func metadataKeyFor(rawPayload bool) string {
	if rawPayload {
		return RawErrorMetadataKey
	}
	return BinaryCloudEventErrorDetailsMetadataKey
}

func setEscapedMetadataDetails(meta *map[string]string, details string, cfg DeadLetterErrorDetailsConfig, key string) error {
	maxLen := min(cfg.MaxLen, MaxDeadLetterErrorDetailsMetadataMaxLen)
	sanitized := escapeAndTruncateDetails(details, maxLen)
	*meta = cloneMetadata(*meta)
	(*meta)[key] = sanitized
	return nil
}

// escapeAndTruncateDetails truncates first (bounding work), escapes to printable
// ASCII for header-safe metadata, then cuts again at an escape boundary if
// needed so the value remains strconv.Unquote-decodable.
func escapeAndTruncateDetails(details string, maxLen int) string {
	truncated := TruncateErrorDetails(details, maxLen)
	q := strconv.QuoteToASCII(truncated)
	q = q[1 : len(q)-1]
	if len(q) <= maxLen {
		return q
	}
	if maxLen <= len(truncatedSuffix) {
		return cutEscaped(q, maxLen)
	}
	return cutEscaped(q, maxLen-len(truncatedSuffix)) + truncatedSuffix
}

// cutEscaped returns the longest prefix of a strconv.QuoteToASCII body that
// is at most n bytes and does not split an escape sequence.
func cutEscaped(q string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for i < len(q) {
		w := 1
		if q[i] == '\\' && i+1 < len(q) {
			switch q[i+1] {
			case 'x':
				w = 4
			case 'u':
				w = 6
			case 'U':
				w = 10
			default:
				w = 2
			}
			if i+w > len(q) {
				break
			}
		}
		if i+w > n {
			break
		}
		i += w
	}
	return q[:i]
}

func enrichCloudEventData(data []byte, details string) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("empty cloud event payload")
	}

	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	if envelope == nil {
		return nil, errors.New("cloud event payload is not a JSON object")
	}
	if _, ok := envelope[contribpubsub.SpecVersionField]; !ok {
		return nil, errNotCloudEvent
	}

	d, err := marshalNoEscape(details)
	if err != nil {
		return nil, err
	}
	envelope[CloudEventErrorDetailsField] = d
	return marshalNoEscape(envelope)
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func cloneMetadata(meta map[string]string) map[string]string {
	out := make(map[string]string, len(meta)+1)
	maps.Copy(out, meta)
	return out
}
