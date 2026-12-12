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
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"unicode/utf8"

	"github.com/dapr/components-contrib/contenttype"
	"github.com/dapr/components-contrib/metadata"
	contribpubsub "github.com/dapr/components-contrib/pubsub"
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

	// CloudEventErrorDetailsField is the CloudEvent extension attribute used
	// when republishing a dead-letter message that is a CloudEvent.
	CloudEventErrorDetailsField = "errordetails"
	// BinaryCloudEventErrorDetailsMetadataKey is the publish metadata key used
	// for binary-mode CloudEvents (attributes arrive as ce_* headers).
	BinaryCloudEventErrorDetailsMetadataKey = "ce_errordetails"
	// RawErrorMetadataKey is the publish metadata/header key used for raw
	// payload dead-letter messages (e.g. Kafka headers).
	RawErrorMetadataKey = "__error"

	truncatedSuffix = "...[truncated]"
)

var deadLetterLog = logger.NewLogger("dapr.runtime.pubsub.deadletter")

// DeadLetterErrorDetailsConfig controls whether and how app error details are
// attached when publishing to a dead-letter topic.
type DeadLetterErrorDetailsConfig struct {
	Enabled    bool
	MaxLen     int
	RawPayload bool
}

// DeadLetterErrorDetailsConfigFromMetadata returns the DLQ error-details
// configuration. Both the preview feature flag and subscription metadata
// deadLetterErrorDetails=true must be set for Enabled to be true.
func DeadLetterErrorDetailsConfigFromMetadata(meta map[string]string, featureEnabled bool) DeadLetterErrorDetailsConfig {
	cfg := DeadLetterErrorDetailsConfig{
		MaxLen: DefaultDeadLetterErrorDetailsMaxLen,
	}
	cfg.RawPayload, _ = metadata.IsRawPayload(meta)

	if !featureEnabled {
		return cfg
	}

	if val, ok := meta[DeadLetterErrorDetailsMetadataKey]; ok && val != "" {
		enabled, err := strconv.ParseBool(val)
		if err != nil {
			deadLetterLog.Warnf("invalid %s metadata value %q: %v", DeadLetterErrorDetailsMetadataKey, val, err)
		} else {
			cfg.Enabled = enabled
		}
	}

	if val, ok := meta[DeadLetterErrorDetailsMaxLenMetadataKey]; ok && val != "" {
		maxLen, err := strconv.Atoi(val)
		if err != nil || maxLen <= 0 {
			deadLetterLog.Warnf("invalid %s metadata value %q: using default %d", DeadLetterErrorDetailsMaxLenMetadataKey, val, DefaultDeadLetterErrorDetailsMaxLen)
		} else if maxLen > MaxDeadLetterErrorDetailsMaxLen {
			deadLetterLog.Warnf("%s metadata value %d exceeds maximum %d; capping", DeadLetterErrorDetailsMaxLenMetadataKey, maxLen, MaxDeadLetterErrorDetailsMaxLen)
			cfg.MaxLen = MaxDeadLetterErrorDetailsMaxLen
		} else {
			cfg.MaxLen = maxLen
		}
	}

	return cfg
}

// WarnIfDeadLetterErrorDetailsRequestedWithoutFeature logs when subscription
// metadata asks for error details but the preview feature is not enabled.
func WarnIfDeadLetterErrorDetailsRequestedWithoutFeature(meta map[string]string, featureEnabled bool, pubsubName, topic string) {
	if featureEnabled {
		return
	}
	val, ok := meta[DeadLetterErrorDetailsMetadataKey]
	if !ok || val == "" {
		return
	}
	enabled, err := strconv.ParseBool(val)
	if err != nil || !enabled {
		return
	}
	deadLetterLog.Warnf("subscription metadata %s=true is set for pubsub %q topic %q, but preview feature PubsubDeadLetterErrorDetails is not enabled; error details will not be attached to dead-letter messages",
		DeadLetterErrorDetailsMetadataKey, pubsubName, topic)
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
// request when configured. For CloudEvents, sets the errordetails extension on
// the event body. For binary-mode CloudEvents, sets ce_errordetails metadata.
// For raw payloads, sets the __error metadata key.
func EnrichDeadLetterRequest(req *contribpubsub.PublishRequest, details string, cfg DeadLetterErrorDetailsConfig) {
	if req == nil {
		return
	}
	if err := enrichDeadLetter(&req.Metadata, &req.Data, req.ContentType, details, cfg); err != nil {
		deadLetterLog.Warnf("failed to attach errordetails to dead-letter CloudEvent: %v", err)
	}
}

// EnrichDeadLetterBulkEntry attaches error details to a single bulk-publish
// entry destined for a dead-letter topic.
func EnrichDeadLetterBulkEntry(entry *contribpubsub.BulkMessageEntry, details string, cfg DeadLetterErrorDetailsConfig) {
	if entry == nil {
		return
	}
	var contentType *string
	if entry.ContentType != "" {
		ct := entry.ContentType
		contentType = &ct
	}
	if err := enrichDeadLetter(&entry.Metadata, &entry.Event, contentType, details, cfg); err != nil {
		deadLetterLog.Warnf("failed to attach errordetails to dead-letter CloudEvent entry %s: %v", entry.EntryId, err)
	}
}

func enrichDeadLetter(meta *map[string]string, data *[]byte, contentType *string, details string, cfg DeadLetterErrorDetailsConfig) error {
	if !cfg.Enabled || details == "" {
		return nil
	}

	if cfg.RawPayload || isBinaryCloudEvent(contentType) {
		// The value can become a broker header, then an HTTP header or gRPC
		// metadata value, so keep it to printable ASCII.
		q := strconv.QuoteToASCII(details)
		sanitized := TruncateErrorDetails(q[1:len(q)-1], cfg.MaxLen)
		*meta = cloneMetadata(*meta)
		key := RawErrorMetadataKey
		if !cfg.RawPayload {
			key = BinaryCloudEventErrorDetailsMetadataKey
		}
		(*meta)[key] = sanitized
		return nil
	}

	details = TruncateErrorDetails(details, cfg.MaxLen)
	enriched, err := enrichCloudEventData(*data, details)
	if err != nil {
		return err
	}
	*data = enriched
	return nil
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

func isBinaryCloudEvent(contentType *string) bool {
	if contentType == nil || *contentType == "" {
		return false
	}
	return contenttype.IsBinaryContentType(*contentType)
}

func cloneMetadata(meta map[string]string) map[string]string {
	out := make(map[string]string, len(meta)+1)
	maps.Copy(out, meta)
	return out
}
