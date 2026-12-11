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
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	contribpubsub "github.com/dapr/components-contrib/pubsub"
	"github.com/dapr/kit/ptr"
)

func TestDeadLetterErrorDetailsConfigFromMetadata(t *testing.T) {
	t.Run("disabled when feature is off", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey: "true",
		}, false)
		assert.False(t, cfg.Enabled)
		assert.Equal(t, DefaultDeadLetterErrorDetailsMaxLen, cfg.MaxLen)
	})

	t.Run("requires subscription metadata opt-in", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(nil, true)
		assert.False(t, cfg.Enabled)
	})

	t.Run("enabled with feature and metadata", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey:       "true",
			DeadLetterErrorDetailsMaxLenMetadataKey: "64",
		}, true)
		assert.True(t, cfg.Enabled)
		assert.Equal(t, 64, cfg.MaxLen)
	})

	t.Run("invalid max len keeps default", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey:       "true",
			DeadLetterErrorDetailsMaxLenMetadataKey: "nope",
		}, true)
		assert.True(t, cfg.Enabled)
		assert.Equal(t, DefaultDeadLetterErrorDetailsMaxLen, cfg.MaxLen)
	})

	t.Run("caps max len", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey:       "true",
			DeadLetterErrorDetailsMaxLenMetadataKey: "999999",
		}, true)
		assert.Equal(t, MaxDeadLetterErrorDetailsMaxLen, cfg.MaxLen)
	})

	t.Run("parses rawPayload", func(t *testing.T) {
		cfg := DeadLetterErrorDetailsConfigFromMetadata(map[string]string{
			DeadLetterErrorDetailsMetadataKey: "true",
			"rawPayload":                      "true",
		}, true)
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

	t.Run("cuts at rune boundary", func(t *testing.T) {
		// 10 'a's then a multi-byte character, then more.
		in := strings.Repeat("a", 10) + "é" + strings.Repeat("x", 20)
		got := TruncateErrorDetails(in, 12)
		assert.True(t, utf8Valid(got) || strings.HasSuffix(got, truncatedSuffix))
		assert.NotContains(t, got, "\xff")
		assert.False(t, strings.ContainsRune(got, '\ufffd'))
	})

	t.Run("maxLen at or below marker length", func(t *testing.T) {
		got := TruncateErrorDetails(strings.Repeat("a", 50), len(truncatedSuffix))
		assert.Len(t, got, len(truncatedSuffix))
		assert.False(t, strings.HasSuffix(got, truncatedSuffix) && len(got) == len(truncatedSuffix) && got != truncatedSuffix)
		assert.Equal(t, strings.Repeat("a", len(truncatedSuffix)), got)
	})
}

func utf8Valid(s string) bool {
	for _, r := range s {
		if r == '\ufffd' {
			return false
		}
	}
	return true
}

func TestEnrichDeadLetterRequest(t *testing.T) {
	// Hand-built so large integers and HTML-sensitive characters stay exact.
	ce := []byte(`{"specversion":"1.0","id":"1","type":"test","source":"test","data":{"hello":"world","id":9007199254740993,"note":"a < b & c > d"}}`)

	t.Run("no-op when disabled or empty", func(t *testing.T) {
		req := &contribpubsub.PublishRequest{Data: append([]byte(nil), ce...)}
		EnrichDeadLetterRequest(req, "boom", DeadLetterErrorDetailsConfig{})
		assert.Equal(t, ce, req.Data)

		EnrichDeadLetterRequest(req, "", DeadLetterErrorDetailsConfig{Enabled: true})
		assert.Equal(t, ce, req.Data)
	})

	t.Run("cloud event errordetails extension", func(t *testing.T) {
		req := &contribpubsub.PublishRequest{Data: append([]byte(nil), ce...)}
		EnrichDeadLetterRequest(req, "processing failed", DeadLetterErrorDetailsConfig{
			Enabled: true,
			MaxLen:  DefaultDeadLetterErrorDetailsMaxLen,
		})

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
		})
		assert.Equal(t, []byte("null"), req.Data)
		assert.Equal(t, map[string]string{"k": "v"}, req.Metadata)
		assert.NotContains(t, req.Metadata, RawErrorMetadataKey)
	})

	t.Run("raw payload __error metadata is printable ASCII", func(t *testing.T) {
		origMeta := map[string]string{"key": "value"}
		req := &contribpubsub.PublishRequest{
			Data:     []byte("raw"),
			Metadata: origMeta,
		}
		EnrichDeadLetterRequest(req, "line1\nline2", DeadLetterErrorDetailsConfig{
			Enabled:    true,
			MaxLen:     DefaultDeadLetterErrorDetailsMaxLen,
			RawPayload: true,
		})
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
		})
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
		})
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
