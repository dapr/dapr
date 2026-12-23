/*
Copyright 2025 The Dapr Authors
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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	nethttp "net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/trace"

	"github.com/dapr/components-contrib/contenttype"
	contribpubsub "github.com/dapr/components-contrib/pubsub"
	channelt "github.com/dapr/dapr/pkg/channel/testing"
	"github.com/dapr/dapr/pkg/config"
	diagConsts "github.com/dapr/dapr/pkg/diagnostics/consts"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	"github.com/dapr/dapr/pkg/runtime/channels"
	rterrors "github.com/dapr/dapr/pkg/runtime/errors"
	runtimePubsub "github.com/dapr/dapr/pkg/runtime/pubsub"
	"github.com/dapr/dapr/pkg/runtime/subscription/postman"
	"github.com/dapr/dapr/pkg/runtime/subscription/todo"
	"github.com/dapr/kit/logger"
)

func TestErrorPublishedNonCloudEventHTTP(t *testing.T) {
	topic := "topic1"

	testPubSubMessage := &runtimePubsub.SubscribedMessage{
		CloudEvent: map[string]any{},
		Topic:      topic,
		Data:       []byte("testing"),
		Metadata:   map[string]string{"pubsubName": "testpubsub"},
		Path:       "topic1",
		PubSub:     "testpubsub",
	}

	fakeReq := invokev1.NewInvokeMethodRequest(testPubSubMessage.Topic).
		WithHTTPExtension(nethttp.MethodPost, "").
		WithRawDataBytes(testPubSubMessage.Data).
		WithContentType(contenttype.CloudEventContentType).
		WithCustomHTTPMetadata(testPubSubMessage.Metadata)
	defer fakeReq.Close()

	t.Run("ok without result body", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)

		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		var (
			appResp contribpubsub.AppResponse
			buf     bytes.Buffer
		)

		require.NoError(t, json.NewEncoder(&buf).Encode(appResp))

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).WithRawData(&buf)
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.Anything, fakeReq).Return(fakeResp, nil)
		require.NoError(t, h.Deliver(t.Context(), testPubSubMessage))
	})

	t.Run("ok with empty body", func(t *testing.T) {
		log.SetOutputLevel(logger.DebugLevel)
		defer log.SetOutputLevel(logger.InfoLevel)

		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).WithRawData(nil)
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.Anything, fakeReq).Return(fakeResp, nil)
		require.NoError(t, h.Deliver(t.Context(), testPubSubMessage))
	})

	t.Run("ok with retry", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("{ \"status\": \"RETRY\"}").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.Anything, fakeReq).Return(fakeResp, nil)

		require.Error(t, h.Deliver(t.Context(), testPubSubMessage))
	})

	t.Run("ok with drop", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("{ \"status\": \"DROP\"}").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.Anything, fakeReq).Return(fakeResp, nil)

		assert.Equal(t, runtimePubsub.ErrMessageDropped, h.Deliver(t.Context(), testPubSubMessage))
	})

	t.Run("ok with unknown", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("{ \"status\": \"UNKNOWN\"}").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.Anything, fakeReq).Return(fakeResp, nil)

		require.Error(t, h.Deliver(t.Context(), testPubSubMessage))
	})

	t.Run("not found response", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(404, "NotFound", nil)
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.Anything, fakeReq).Return(fakeResp, nil)

		assert.Equal(t, runtimePubsub.ErrMessageDropped, h.Deliver(t.Context(), testPubSubMessage))
	})
}

func TestDeliverRestoresTraceState(t *testing.T) {
	traceID, err := trace.TraceIDFromHex("00112233445566778899aabbccddeeff")
	require.NoError(t, err)
	spanID, err := trace.SpanIDFromHex("0011223344556677")
	require.NoError(t, err)
	traceState, err := trace.ParseTraceState("vendor=value")
	require.NoError(t, err)

	cloudEvent := contribpubsub.NewCloudEventsEnvelope("", "", contribpubsub.DefaultCloudEventType, "", "topic",
		"pubsub", "", []byte("message"), "00-00112233445566778899aabbccddeeff-0011223344556677-01", traceState.String())
	message := &runtimePubsub.SubscribedMessage{
		CloudEvent: cloudEvent,
		Topic:      "topic",
		Data:       []byte("message"),
		Path:       "topic",
	}

	response := invokev1.NewInvokeMethodResponse(200, "OK", nil).WithRawDataString(`{"status":"SUCCESS"}`)
	defer response.Close()
	mockAppChannel := new(channelt.MockAppChannel)
	mockAppChannel.On("InvokeMethod", mock.MatchedBy(func(ctx context.Context) bool {
		spanContext := trace.SpanContextFromContext(ctx)
		return spanContext.TraceID() == traceID && spanContext.SpanID() == spanID &&
			spanContext.TraceState().String() == traceState.String()
	}), mock.Anything).Return(response, nil)

	h := New(Options{
		Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		Tracing:  &config.TracingSpec{SamplingRate: "1"},
	})

	require.NoError(t, h.Deliver(t.Context(), message))
	mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
}

func TestDeliverRestoresBaggage(t *testing.T) {
	cloudEvent := contribpubsub.NewCloudEventsEnvelope("", "", contribpubsub.DefaultCloudEventType, "", "topic",
		"pubsub", "", []byte("message"), "", "")
	cloudEvent[diagConsts.BaggageHeader] = "key2=value2,key1=value1"
	message := &runtimePubsub.SubscribedMessage{
		CloudEvent: cloudEvent,
		Topic:      "topic",
		Data:       []byte("message"),
		Path:       "topic",
	}

	response := invokev1.NewInvokeMethodResponse(200, "OK", nil).WithRawDataString(`{"status":"SUCCESS"}`)
	defer response.Close()
	mockAppChannel := new(channelt.MockAppChannel)
	mockAppChannel.On("InvokeMethod", mock.MatchedBy(func(ctx context.Context) bool {
		return baggage.FromContext(ctx).Len() == 0
	}), mock.MatchedBy(func(req *invokev1.InvokeMethodRequest) bool {
		return slices.Equal(req.Metadata()[diagConsts.BaggageHeader].GetValues(), []string{"key2=value2,key1=value1"})
	})).Return(response, nil)

	parentBaggage, err := baggage.Parse("parent=value")
	require.NoError(t, err)
	ctx := baggage.ContextWithBaggage(t.Context(), parentBaggage)

	h := New(Options{Channels: new(channels.Channels).WithAppChannel(mockAppChannel)})
	require.NoError(t, h.Deliver(ctx, message))
	mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
}

func TestDeliverBulkDoesNotPropagateEntryContext(t *testing.T) {
	parentTraceID, err := trace.TraceIDFromHex("ffeeddccbbaa99887766554433221100")
	require.NoError(t, err)
	parentSpanID, err := trace.SpanIDFromHex("7766554433221100")
	require.NoError(t, err)
	parentSpanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: parentTraceID,
		SpanID:  parentSpanID,
	})
	parentBaggage, err := baggage.Parse("parent=value")
	require.NoError(t, err)
	ctx := trace.ContextWithSpanContext(t.Context(), parentSpanContext)
	ctx = baggage.ContextWithBaggage(ctx, parentBaggage)

	const (
		firstEntryID  = "entry-1"
		secondEntryID = "entry-2"
	)
	response := invokev1.NewInvokeMethodResponse(200, "OK", nil).WithRawDataString(
		`{"statuses":[{"entryId":"entry-1","status":"SUCCESS"},{"entryId":"entry-2","status":"SUCCESS"}]}`,
	)
	defer response.Close()
	mockAppChannel := new(channelt.MockAppChannel)
	mockAppChannel.On("InvokeMethod", mock.MatchedBy(func(ctx context.Context) bool {
		spanContext := trace.SpanContextFromContext(ctx)
		return spanContext.TraceID() == parentTraceID && spanContext.SpanID() == parentSpanID &&
			baggage.FromContext(ctx).String() == parentBaggage.String()
	}), mock.Anything).Return(response, nil)

	entries := []contribpubsub.BulkMessageEntry{
		{EntryId: firstEntryID, Event: []byte("first"), ContentType: "text/plain"},
		{EntryId: secondEntryID, Event: []byte("second"), ContentType: "text/plain"},
	}
	psm := todo.BulkSubscribedMessage{
		PubSubMessages: []todo.Message{
			{
				CloudEvent: map[string]any{
					contribpubsub.TraceParentField: "00-00112233445566778899aabbccddeeff-0011223344556677-01",
					diagConsts.BaggageHeader:       "first=value",
				},
				RawData: &runtimePubsub.BulkSubscribeMessageItem{EntryId: firstEntryID},
				Entry:   &entries[0],
			},
			{
				CloudEvent: map[string]any{
					contribpubsub.TraceParentField: "00-112233445566778899aabbccddeeff00-1122334455667788-01",
					diagConsts.BaggageHeader:       "second=value",
				},
				RawData: &runtimePubsub.BulkSubscribeMessageItem{EntryId: secondEntryID},
				Entry:   &entries[1],
			},
		},
		Topic:  "topic1",
		Pubsub: "testpubsub",
		Path:   "topic1",
		Length: 2,
	}
	entryIDIndexMap := map[string]int{firstEntryID: 0, secondEntryID: 1}
	bulkResponses := make([]contribpubsub.BulkSubscribeResponseEntry, 0, 2)
	bulkSubDiag := todo.NewBulkSubIngressDiagnostics()
	bscData := todo.BulkSubscribeCallData{
		BulkResponses:   &bulkResponses,
		BulkSubDiag:     bulkSubDiag,
		EntryIdIndexMap: &entryIDIndexMap,
		PsName:          psm.Pubsub,
		Topic:           psm.Topic,
	}
	bsrr := todo.BulkSubscribeResiliencyRes{Envelope: map[string]any{}}
	h := New(Options{
		Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		Tracing:  &config.TracingSpec{SamplingRate: "1"},
	})

	require.NoError(t, h.DeliverBulk(ctx, &postman.DeliverBulkRequest{
		BulkSubCallData:      &bscData,
		BulkSubMsg:           &psm,
		BulkSubResiliencyRes: &bsrr,
	}))
	mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
}

func TestOnNewPublishedMessage(t *testing.T) {
	topic := "topic1"

	matchContextInterface := func(v any) bool {
		_, ok := v.(context.Context)
		return ok
	}

	envelope := contribpubsub.NewCloudEventsEnvelope("", "", contribpubsub.DefaultCloudEventType, "", topic,
		"testpubsub2", "", []byte("Test Message"), "", "")
	b, err := json.Marshal(envelope)
	require.NoError(t, err)

	testPubSubMessage := &runtimePubsub.SubscribedMessage{
		CloudEvent: envelope,
		Topic:      topic,
		Data:       b,
		Metadata:   map[string]string{"pubsubName": "testpubsub"},
		Path:       "topic1",
	}

	fakeReq := invokev1.NewInvokeMethodRequest(testPubSubMessage.Topic).
		WithHTTPExtension(nethttp.MethodPost, "").
		WithRawDataBytes(testPubSubMessage.Data).
		WithContentType(contenttype.CloudEventContentType).
		WithCustomHTTPMetadata(testPubSubMessage.Metadata)
	defer fakeReq.Close()

	t.Run("succeeded to publish message to user app with empty response", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		var (
			appResp contribpubsub.AppResponse
			buf     bytes.Buffer
		)

		require.NoError(t, json.NewEncoder(&buf).Encode(appResp))

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).WithRawData(&buf)
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		require.NoError(t, h.Deliver(t.Context(), testPubSubMessage))
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("succeeded to publish message without TraceID", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		// User App subscribes 1 topics via http app channel
		var (
			appResp contribpubsub.AppResponse
			buf     bytes.Buffer
		)

		require.NoError(t, json.NewEncoder(&buf).Encode(appResp))

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).WithRawData(&buf)
		defer fakeResp.Close()

		// Generate a new envelope to avoid affecting other tests by modifying shared `envelope`
		envelopeNoTraceID := contribpubsub.NewCloudEventsEnvelope(
			"", "", contribpubsub.DefaultCloudEventType, "", topic, "testpubsub2", "",
			[]byte("Test Message"), "", "")
		delete(envelopeNoTraceID, contribpubsub.TraceIDField)
		bNoTraceID, err := json.Marshal(envelopeNoTraceID)
		require.NoError(t, err)

		message := &runtimePubsub.SubscribedMessage{
			CloudEvent: envelopeNoTraceID,
			Topic:      topic,
			Data:       bNoTraceID,
			Metadata:   map[string]string{"pubsubName": "testpubsub"},
			Path:       "topic1",
		}

		fakeReqNoTraceID := invokev1.NewInvokeMethodRequest(message.Topic).
			WithHTTPExtension(nethttp.MethodPost, "").
			WithRawDataBytes(message.Data).
			WithContentType(contenttype.CloudEventContentType).
			WithCustomHTTPMetadata(testPubSubMessage.Metadata)
		defer fakeReqNoTraceID.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReqNoTraceID).Return(fakeResp, nil)

		require.NoError(t, h.Deliver(t.Context(), message))
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("succeeded to publish message to user app with non-json response", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("OK").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		require.NoError(t, h.Deliver(t.Context(), testPubSubMessage))
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("succeeded to publish message to user app with status", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("{ \"status\": \"SUCCESS\"}").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		require.NoError(t, h.Deliver(t.Context(), testPubSubMessage))
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("succeeded to publish message to user app but app ask for retry", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("{ \"status\": \"RETRY\"}").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		var cloudEvent map[string]any
		json.Unmarshal(testPubSubMessage.Data, &cloudEvent)
		expectedClientError := fmt.Errorf("RETRY status returned from app while processing pub/sub event %v: %w", cloudEvent["id"].(string), rterrors.NewRetriable(nil))
		assert.Equal(t, expectedClientError.Error(), h.Deliver(t.Context(), testPubSubMessage).Error())
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("succeeded to publish message to user app but app ask to drop", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("{ \"status\": \"DROP\"}").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		assert.Equal(t, runtimePubsub.ErrMessageDropped, h.Deliver(t.Context(), testPubSubMessage))
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("DROP with string message attaches details", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString(`{"status":"DROP","message":"bad payload"}`).
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		err := h.Deliver(t.Context(), testPubSubMessage)
		require.ErrorIs(t, err, runtimePubsub.ErrMessageDropped)
		assert.Equal(t, "bad payload", runtimePubsub.ErrorDetails(err))
	})

	t.Run("non-string DROP message is ignored and still drops", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString(`{"status":"DROP","message":{"code":1}}`).
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		err := h.Deliver(t.Context(), testPubSubMessage)
		require.ErrorIs(t, err, runtimePubsub.ErrMessageDropped)
		assert.Empty(t, runtimePubsub.ErrorDetails(err))
	})

	t.Run("non-string RETRY message is ignored and still retries", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString(`{"status":"RETRY","message":42}`).
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		err := h.Deliver(t.Context(), testPubSubMessage)
		require.Error(t, err)
		assert.Empty(t, runtimePubsub.ErrorDetails(err))
		assert.Contains(t, err.Error(), "RETRY status returned")
	})

	t.Run("RETRY with string message attaches details without changing Error text", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString(`{"status":"RETRY","message":"try again"}`).
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		err := h.Deliver(t.Context(), testPubSubMessage)
		require.Error(t, err)
		assert.Equal(t, "try again", runtimePubsub.ErrorDetails(err))
		var cloudEvent map[string]any
		require.NoError(t, json.Unmarshal(testPubSubMessage.Data, &cloudEvent))
		expected := fmt.Errorf("RETRY status returned from app while processing pub/sub event %v: %w", cloudEvent["id"].(string), rterrors.NewRetriable(nil))
		assert.Equal(t, expected.Error(), err.Error())
	})

	t.Run("succeeded to publish message to user app but app returned unknown status code", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("{ \"status\": \"not_valid\"}").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		require.Error(t, h.Deliver(t.Context(), testPubSubMessage), "expected error on unknown status")
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("succeeded to publish message to user app but app returned empty status code", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("{ \"message\": \"empty status\"}").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		require.NoError(t, h.Deliver(t.Context(), testPubSubMessage), "expected no error on empty status")
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("succeeded to publish message to user app and app returned unexpected json response", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		// User App subscribes 1 topics via http app channel
		fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).
			WithRawDataString("{ \"message\": \"success\"}").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		require.NoError(t, h.Deliver(t.Context(), testPubSubMessage), "expected no error on unknown status")
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("failed to publish message error on invoking method", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		invokeError := errors.New("error invoking method")

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(nil, invokeError)

		err := h.Deliver(t.Context(), testPubSubMessage)
		expectedError := fmt.Errorf("error returned from app channel while sending pub/sub event to app: %w", rterrors.NewRetriable(invokeError))
		assert.Equal(t, expectedError.Error(), err.Error(), "expected errors to match")
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("failed to publish message to user app with 404", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(404, "Not Found", nil).
			WithRawDataString("Not found").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		err := h.Deliver(t.Context(), testPubSubMessage)

		require.ErrorIs(t, err, runtimePubsub.ErrMessageDropped, "expected error to be ErrMessageDropped")
		// The raw callback body is not dead-letter detail; only the app's message field is.
		assert.Empty(t, runtimePubsub.ErrorDetails(err))
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})

	t.Run("failed to publish message to user app with 500", func(t *testing.T) {
		mockAppChannel := new(channelt.MockAppChannel)
		h := New(Options{
			Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
		})

		fakeResp := invokev1.NewInvokeMethodResponse(500, "Internal Error", nil).
			WithRawDataString("Internal Error").
			WithContentType("application/json")
		defer fakeResp.Close()

		mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), fakeReq).Return(fakeResp, nil)

		err := h.Deliver(t.Context(), testPubSubMessage)

		var cloudEvent map[string]any
		json.Unmarshal(testPubSubMessage.Data, &cloudEvent)
		errMsg := fmt.Sprintf("retriable error returned from app while processing pub/sub event %v, topic: %v, body: Internal Error. status code returned: 500", cloudEvent["id"].(string), cloudEvent["topic"])
		expectedClientError := rterrors.NewRetriable(errors.New(errMsg))
		assert.Equal(t, expectedClientError.Error(), err.Error())
		mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
	})
}

// A publisher fully controls the CloudEvent trace fields. When they deserialize
// to a non-string type (number, bool, object), delivery must not panic; the
// trace context is simply skipped. See the matching gRPC postman behaviour.
func TestDeliverNonStringTraceID(t *testing.T) {
	matchContextInterface := func(v any) bool {
		_, ok := v.(context.Context)
		return ok
	}

	cases := map[string]struct {
		field string
		value any
	}{
		"float64 traceparent": {contribpubsub.TraceParentField, float64(12345)},
		"bool traceparent":    {contribpubsub.TraceParentField, true},
		"object traceparent":  {contribpubsub.TraceParentField, map[string]any{"x": 1}},
		"float64 traceid":     {contribpubsub.TraceIDField, float64(12345)},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			mockAppChannel := new(channelt.MockAppChannel)
			h := New(Options{
				Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
			})

			var buf bytes.Buffer
			require.NoError(t, json.NewEncoder(&buf).Encode(contribpubsub.AppResponse{Status: contribpubsub.Success}))
			fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).WithRawData(&buf)
			defer fakeResp.Close()

			mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), mock.Anything).Return(fakeResp, nil)

			msg := &runtimePubsub.SubscribedMessage{
				CloudEvent: map[string]any{
					contribpubsub.IDField: "1",
					tc.field:              tc.value,
				},
				Topic: "topic1",
				Data:  []byte("data"),
				Path:  "topic1",
			}

			require.NotPanics(t, func() {
				require.NoError(t, h.Deliver(t.Context(), msg))
			})
			mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
		})
	}
}

func TestDeliverBulkNonStringTraceID(t *testing.T) {
	matchContextInterface := func(v any) bool {
		_, ok := v.(context.Context)
		return ok
	}

	mockAppChannel := new(channelt.MockAppChannel)
	h := New(Options{
		Channels: new(channels.Channels).WithAppChannel(mockAppChannel),
	})

	const entryID = "entry-1"

	var buf bytes.Buffer
	require.NoError(t, json.NewEncoder(&buf).Encode(contribpubsub.AppBulkResponse{
		AppResponses: []contribpubsub.AppBulkResponseEntry{{EntryId: entryID, Status: contribpubsub.Success}},
	}))
	fakeResp := invokev1.NewInvokeMethodResponse(200, "OK", nil).WithRawData(&buf).WithContentType("application/json")
	defer fakeResp.Close()

	mockAppChannel.On("InvokeMethod", mock.MatchedBy(matchContextInterface), mock.Anything).Return(fakeResp, nil)

	entryIdIndexMap := map[string]int{entryID: 0} //nolint:stylecheck
	bulkResponses := make([]contribpubsub.BulkSubscribeResponseEntry, 1)
	bulkSubDiag := todo.NewBulkSubIngressDiagnostics()

	bscData := todo.BulkSubscribeCallData{
		BulkResponses:   &bulkResponses,
		BulkSubDiag:     bulkSubDiag,
		EntryIdIndexMap: &entryIdIndexMap,
		PsName:          "testpubsub",
		Topic:           "topic1",
	}

	entry := contribpubsub.BulkMessageEntry{EntryId: entryID, Event: []byte("data"), ContentType: "text/plain"}
	psm := todo.BulkSubscribedMessage{
		PubSubMessages: []todo.Message{{
			CloudEvent: map[string]any{
				contribpubsub.IDField:          "1",
				contribpubsub.TraceParentField: float64(12345),
			},
			RawData: &runtimePubsub.BulkSubscribeMessageItem{EntryId: entryID},
			Entry:   &entry,
		}},
		Topic:  "topic1",
		Pubsub: "testpubsub",
		Path:   "topic1",
		Length: 1,
	}

	bsrr := todo.BulkSubscribeResiliencyRes{
		Entries:  make([]contribpubsub.BulkSubscribeResponseEntry, 0),
		Envelope: map[string]any{},
	}

	req := &postman.DeliverBulkRequest{
		BulkSubCallData:      &bscData,
		BulkSubMsg:           &psm,
		BulkSubResiliencyRes: &bsrr,
	}

	require.NotPanics(t, func() {
		require.NoError(t, h.DeliverBulk(t.Context(), req))
	})
	mockAppChannel.AssertNumberOfCalls(t, "InvokeMethod", 1)
}
