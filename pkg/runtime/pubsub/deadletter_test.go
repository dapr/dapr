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
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	contribpubsub "github.com/dapr/components-contrib/pubsub"
	"github.com/dapr/kit/ptr"
)

func TestDeadLetterErrorDetailsConfigFromMetadata(t *testing.T) {
	t.Run("disabled when feature is off", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey: "true",
		}, false, "ps", "topic")
		assert.False(t, cfg.Enabled)
		assert.Equal(t, DefaultDeadLetterErrorDetailsMaxLen, cfg.MaxLen)
	})

	t.Run("requires subscription metadata opt-in", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(nil, true, "ps", "topic")
		assert.False(t, cfg.Enabled)
	})

	t.Run("enabled with feature and metadata", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey:       "true",
			DeadLetterErrorDetailsMaxLenMetadataKey: "64",
		}, true, "ps", "topic")
		assert.True(t, cfg.Enabled)
		assert.Equal(t, 64, cfg.MaxLen)
	})

	t.Run("invalid max len keeps default", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey:       "true",
			DeadLetterErrorDetailsMaxLenMetadataKey: "nope",
		}, true, "ps", "topic")
		assert.True(t, cfg.Enabled)
		assert.Equal(t, DefaultDeadLetterErrorDetailsMaxLen, cfg.MaxLen)
	})

	t.Run("caps max len", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey:       "true",
			DeadLetterErrorDetailsMaxLenMetadataKey: "999999",
		}, true, "ps", "topic")
		assert.Equal(t, MaxDeadLetterErrorDetailsMaxLen, cfg.MaxLen)
	})

	t.Run("parses rawPayload", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey: "true",
			"rawPayload":                      "true",
		}, true, "ps", "topic")
		assert.True(t, cfg.Enabled)
		assert.True(t, cfg.RawPayload)
	})
}

func TestTruncateErrorDetails(t *testing.T) {
	assert.Empty(t, TruncateErrorDetails("", 10))
	assert.Equal(t, "short", TruncateErrorDetails("short", 10))

	long := strings.Repeat("a", 50)
	got := TruncateErrorDetails(long, 20)
	assert.Len(t, got, 20)
	assert.True(t, strings.HasSuffix(got, truncatedSuffix))

	t.Run("cuts at rune boundary without marker", func(t *testing.T) {
		// 10 'a's then a multi-byte character; maxLen 11 splits é without the fix.
		in := strings.Repeat("a", 10) + "é" + strings.Repeat("x", 20)
		got := TruncateErrorDetails(in, 11)
		assert.True(t, utf8.ValidString(got))
		assert.Equal(t, strings.Repeat("a", 10), got)
	})

	t.Run("cuts at rune boundary with marker", func(t *testing.T) {
		in := strings.Repeat("a", 10) + "é" + strings.Repeat("x", 20)
		// maxLen 30 leaves room for the marker; cut must not split é.
		got := TruncateErrorDetails(in, 30)
		assert.True(t, utf8.ValidString(got))
		assert.True(t, strings.HasSuffix(got, truncatedSuffix))
		assert.False(t, strings.ContainsRune(got, '\ufffd'))
	})

	t.Run("maxLen at or below marker length", func(t *testing.T) {
		got := TruncateErrorDetails(strings.Repeat("a", 50), len(truncatedSuffix))
		assert.Len(t, got, len(truncatedSuffix))
		assert.Equal(t, strings.Repeat("a", len(truncatedSuffix)), got)
	})
}

func TestEscapeAndTruncateDetails(t *testing.T) {
	t.Run("escape sequences are not split", func(t *testing.T) {
		// After QuoteToASCII, é becomes \u00e9. Cutting must not leave "\u0".
		in := strings.Repeat("a", 5) + "é" + strings.Repeat("x", 100)
		got := escapeAndTruncateDetails(in, 12)
		assert.LessOrEqual(t, len(got), 12)
		base, _ := strings.CutSuffix(got, truncatedSuffix)
		_, err := strconv.Unquote(`"` + base + `"`)
		require.NoError(t, err)
	})

	t.Run("marker branch does not split escape sequence", func(t *testing.T) {
		in := strings.Repeat("a", 1007) + "é" + strings.Repeat("x", 100)
		got := escapeAndTruncateDetails(in, 1024)
		assert.Equal(t, strings.Repeat("a", 1007)+truncatedSuffix, got)
		base, ok := strings.CutSuffix(got, truncatedSuffix)
		require.True(t, ok)
		_, err := strconv.Unquote(`"` + base + `"`)
		require.NoError(t, err)
	})

	t.Run("metadata path enforces 8 KiB cap", func(t *testing.T) {
		req := &contribpubsub.PublishRequest{Data: []byte("raw")}
		big := strings.Repeat("a", MaxDeadLetterErrorDetailsMetadataMaxLen+500)
		applied := EnrichDeadLetterRequest(req, big, DeadLetterErrorDetailsConfig{
			Enabled:    true,
			MaxLen:     MaxDeadLetterErrorDetailsMaxLen,
			RawPayload: true,
		}, false)
		require.True(t, applied)
		got := req.Metadata[RawErrorMetadataKey]
		assert.Equal(t, MaxDeadLetterErrorDetailsMetadataMaxLen, len(got))
		assert.True(t, strings.HasSuffix(got, truncatedSuffix))
	})

	t.Run("newline is escaped after truncate", func(t *testing.T) {
		got := escapeAndTruncateDetails("line1\nline2", 1024)
		assert.Equal(t, `line1\nline2`, got)
		unquoted, err := strconv.Unquote(`"` + got + `"`)
		require.NoError(t, err)
		assert.Equal(t, "line1\nline2", unquoted)
	})
}

func TestEnrichDeadLetterRequest(t *testing.T) {
	// Hand-built so large integers and HTML-sensitive characters stay exact.
	ce := []byte(`{"specversion":"1.0","id":"1","type":"test","source":"test","data":{"hello":"world","id":9007199254740993,"note":"a < b & c > d"}}`)

	t.Run("no-op when disabled or empty", func(t *testing.T) {
		req := &contribpubsub.PublishRequest{Data: append([]byte(nil), ce...)}
		EnrichDeadLetterRequest(req, "boom", DeadLetterErrorDetailsConfig{}, false)
		assert.Equal(t, ce, req.Data)

		EnrichDeadLetterRequest(req, "", DeadLetterErrorDetailsConfig{Enabled: true}, false)
		assert.Equal(t, ce, req.Data)
	})

	t.Run("cloud event errordetails extension", func(t *testing.T) {
		req := &contribpubsub.PublishRequest{Data: append([]byte(nil), ce...)}
		EnrichDeadLetterRequest(req, "processing failed", DeadLetterErrorDetailsConfig{
			Enabled: true,
			MaxLen:  DefaultDeadLetterErrorDetailsMaxLen,
		}, false)

		var envelope map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(req.Data, &envelope))
		var details string
		require.NoError(t, json.Unmarshal(envelope[CloudEventErrorDetailsField], &details))
		assert.Equal(t, "processing failed", details)

		// Large integers and HTML-sensitive characters in original values are preserved.
		assert.Contains(t, string(envelope["data"]), "9007199254740993")
		assert.Contains(t, string(envelope["data"]), "a < b & c > d")
	})

	t.Run("null cloud event body does not panic", func(t *testing.T) {
		req := &contribpubsub.PublishRequest{Data: []byte("null")}
		origMeta := map[string]string{"k": "v"}
		req.Metadata = origMeta
		EnrichDeadLetterRequest(req, "boom", DeadLetterErrorDetailsConfig{
			Enabled: true,
			MaxLen:  DefaultDeadLetterErrorDetailsMaxLen,
		}, false)
		assert.Equal(t, []byte("null"), req.Data)
		assert.Equal(t, map[string]string{"k": "v"}, req.Metadata)
		assert.NotContains(t, req.Metadata, RawErrorMetadataKey)
	})

	t.Run("non-cloud-event JSON uses errordetails metadata", func(t *testing.T) {
		req := &contribpubsub.PublishRequest{
			Data:     []byte(`{"hello":"world"}`),
			Metadata: map[string]string{},
		}
		EnrichDeadLetterRequest(req, "boom", DeadLetterErrorDetailsConfig{
			Enabled: true,
			MaxLen:  DefaultDeadLetterErrorDetailsMaxLen,
		}, false)
		assert.JSONEq(t, `{"hello":"world"}`, string(req.Data))
		assert.Equal(t, "boom", req.Metadata[RawErrorMetadataKey])
		assert.NotContains(t, string(req.Data), CloudEventErrorDetailsField)
	})

	t.Run("raw payload errordetails metadata is printable ASCII", func(t *testing.T) {
		origMeta := map[string]string{"key": "value"}
		req := &contribpubsub.PublishRequest{
			Data:     []byte("raw"),
			Metadata: origMeta,
		}
		EnrichDeadLetterRequest(req, "line1\nline2", DeadLetterErrorDetailsConfig{
			Enabled:    true,
			MaxLen:     DefaultDeadLetterErrorDetailsMaxLen,
			RawPayload: true,
		}, false)
		assert.Equal(t, `line1\nline2`, req.Metadata[RawErrorMetadataKey])
		assert.Equal(t, "value", req.Metadata["key"])
		assert.Equal(t, []byte("raw"), req.Data)
		// Caller map must not be mutated.
		assert.NotContains(t, origMeta, RawErrorMetadataKey)
	})

	t.Run("binary cloud event uses ce_errordetails metadata", func(t *testing.T) {
		origMeta := map[string]string{"ce_id": "1"}
		req := &contribpubsub.PublishRequest{
			Data:        []byte("not-json-payload"),
			Metadata:    origMeta,
			ContentType: ptr.Of("application/octet-stream"),
		}
		EnrichDeadLetterRequest(req, "app failed", DeadLetterErrorDetailsConfig{
			Enabled: true,
			MaxLen:  DefaultDeadLetterErrorDetailsMaxLen,
		}, true)
		assert.Equal(t, []byte("not-json-payload"), req.Data)
		assert.Equal(t, "app failed", req.Metadata[BinaryCloudEventErrorDetailsMetadataKey])
		assert.NotContains(t, origMeta, BinaryCloudEventErrorDetailsMetadataKey)
	})

	t.Run("truncates details", func(t *testing.T) {
		req := &contribpubsub.PublishRequest{
			Data:     []byte("raw"),
			Metadata: map[string]string{},
		}
		details := strings.Repeat("x", 100)
		EnrichDeadLetterRequest(req, details, DeadLetterErrorDetailsConfig{
			Enabled:    true,
			MaxLen:     32,
			RawPayload: true,
		}, false)
		assert.LessOrEqual(t, len(req.Metadata[RawErrorMetadataKey]), 32)
	})
}

func TestEnrichDeadLetterBulkEntry(t *testing.T) {
	ce := []byte(`{"specversion":"1.0","id":"1","type":"test","source":"test","data":"x"}`)
	entry := &contribpubsub.BulkMessageEntry{
		EntryId:     "e1",
		Event:       append([]byte(nil), ce...),
		ContentType: "application/cloudevents+json",
		Metadata:    map[string]string{"k": "v"},
	}
	EnrichDeadLetterBulkEntry(entry, "bulk failed", DeadLetterErrorDetailsConfig{
		Enabled: true,
		MaxLen:  DefaultDeadLetterErrorDetailsMaxLen,
	})
	var envelope map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(entry.Event, &envelope))
	var details string
	require.NoError(t, json.Unmarshal(envelope[CloudEventErrorDetailsField], &details))
	assert.Equal(t, "bulk failed", details)
	assert.Equal(t, "v", entry.Metadata["k"])
}

func TestMessageError(t *testing.T) {
	err := NewMessageDroppedError("bad payload")
	require.ErrorIs(t, err, ErrMessageDropped)
	assert.Equal(t, "bad payload", ErrorDetails(err))
	assert.Equal(t, ErrMessageDropped.Error(), err.Error())

	require.NoError(t, NewMessageError(nil, ""))
	assert.Empty(t, ErrorDetails(assert.AnError))
}

func TestPublishDeadLetterFallsBackWithoutDetails(t *testing.T) {
	t.Run("retries the original request when the enriched publish fails", func(t *testing.T) {
		var calls []*contribpubsub.PublishRequest
		publish := func(_ context.Context, r *contribpubsub.PublishRequest) error {
			calls = append(calls, r)
			if len(calls) == 1 {
				return errors.New("message too large")
			}
			return nil
		}
		req := &contribpubsub.PublishRequest{Data: []byte("raw"), Metadata: map[string]string{"k": "v"}}

		err := PublishDeadLetter(t.Context(), req, "boom", DeadLetterErrorDetailsConfig{
			Enabled:    true,
			MaxLen:     DefaultDeadLetterErrorDetailsMaxLen,
			RawPayload: true,
		}, false, publish)
		require.NoError(t, err)
		require.Len(t, calls, 2)
		assert.Equal(t, "boom", calls[0].Metadata[RawErrorMetadataKey])
		assert.NotContains(t, calls[1].Metadata, RawErrorMetadataKey)
		assert.Equal(t, "v", calls[1].Metadata["k"])
	})

	t.Run("returns the error when the original publish also fails", func(t *testing.T) {
		calls := 0
		publish := func(_ context.Context, _ *contribpubsub.PublishRequest) error {
			calls++
			return errors.New("broker down")
		}
		req := &contribpubsub.PublishRequest{Data: []byte("raw")}

		err := PublishDeadLetter(t.Context(), req, "boom", DeadLetterErrorDetailsConfig{
			Enabled:    true,
			MaxLen:     DefaultDeadLetterErrorDetailsMaxLen,
			RawPayload: true,
		}, false, publish)
		require.Error(t, err)
		assert.Equal(t, 2, calls)
	})

	t.Run("does not retry when the broker does not know the topic", func(t *testing.T) {
		calls := 0
		publish := func(_ context.Context, _ *contribpubsub.PublishRequest) error {
			calls++
			return NotFoundError{PubsubName: "ps"}
		}
		req := &contribpubsub.PublishRequest{Data: []byte("raw")}

		err := PublishDeadLetter(t.Context(), req, "boom", DeadLetterErrorDetailsConfig{
			Enabled:    true,
			MaxLen:     DefaultDeadLetterErrorDetailsMaxLen,
			RawPayload: true,
		}, false, publish)
		require.ErrorAs(t, err, new(NotFoundError))
		assert.Equal(t, 1, calls)
	})

	t.Run("retries without details when the enriched publish used its share of the deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
		defer cancel()

		var calls []*contribpubsub.PublishRequest
		publish := func(c context.Context, r *contribpubsub.PublishRequest) error {
			calls = append(calls, r)
			if len(calls) == 1 {
				<-c.Done()
				return errors.New("outbound retry still running")
			}
			return nil
		}
		req := &contribpubsub.PublishRequest{Data: []byte("raw")}

		err := PublishDeadLetter(ctx, req, "boom", DeadLetterErrorDetailsConfig{
			Enabled:    true,
			MaxLen:     DefaultDeadLetterErrorDetailsMaxLen,
			RawPayload: true,
		}, false, publish)
		require.NoError(t, err)
		require.Len(t, calls, 2)
		assert.Equal(t, "boom", calls[0].Metadata[RawErrorMetadataKey])
		assert.NotContains(t, calls[1].Metadata, RawErrorMetadataKey)
	})

	t.Run("does not retry when enrichment changed nothing", func(t *testing.T) {
		calls := 0
		publish := func(_ context.Context, _ *contribpubsub.PublishRequest) error {
			calls++
			return errors.New("broker down")
		}
		req := &contribpubsub.PublishRequest{Data: []byte("raw")}

		err := PublishDeadLetter(t.Context(), req, "", DeadLetterErrorDetailsConfig{Enabled: true}, false, publish)
		require.Error(t, err)
		assert.Equal(t, 1, calls)
	})
}

func TestEnrichedPublishContext(t *testing.T) {
	t.Run("without a deadline the context has none", func(t *testing.T) {
		ctx, cancel := EnrichedPublishContext(t.Context())
		defer cancel()
		_, ok := ctx.Deadline()
		assert.False(t, ok)
	})

	t.Run("with a deadline the enriched publish gets about half of the time left", func(t *testing.T) {
		parent, cancelParent := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancelParent()
		ctx, cancel := EnrichedPublishContext(parent)
		defer cancel()
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		left := time.Until(deadline)
		assert.InDelta(t, float64(5*time.Second), float64(left), float64(500*time.Millisecond))
	})
}
