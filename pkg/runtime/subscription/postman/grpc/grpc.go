/*
Copyright 2025  The Dapr Authors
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

package grpc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
	grpclib "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	contribpubsub "github.com/dapr/components-contrib/pubsub"
	"github.com/dapr/dapr/pkg/api/grpc/manager"
	"github.com/dapr/dapr/pkg/config"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	rterrors "github.com/dapr/dapr/pkg/runtime/errors"
	"github.com/dapr/dapr/pkg/runtime/pubsub"
	"github.com/dapr/dapr/pkg/runtime/subscription/postman"
	"github.com/dapr/dapr/pkg/runtime/subscription/todo"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.processor.pubsub.subscription.grpc")

// deadLetterPublishTimeout is the deadline given to a DLQ publish issued
// from this postman. The parent inbound context arrives here without
// usable time budget after the resiliency policy exhausts, so the publish
// is given a fresh deadline. Matches the value used in
// pkg/runtime/subscription and the HTTP postman.
const deadLetterPublishTimeout = 30 * time.Second

type Options struct {
	Channel *manager.Manager
	Tracing *config.TracingSpec
	Adapter pubsub.Adapter
}

type grpc struct {
	channel     *manager.Manager
	tracingSpec *config.TracingSpec
	adapter     pubsub.Adapter
}

func New(opts Options) postman.Interface {
	return &grpc{
		channel:     opts.Channel,
		tracingSpec: opts.Tracing,
		adapter:     opts.Adapter,
	}
}

func (g *grpc) Deliver(ctx context.Context, msg *pubsub.SubscribedMessage) error {
	cloudEvent := msg.CloudEvent

	// The app client is acquired before the delivery span is started, so that
	// failing to get one cannot return an error alongside a span that nothing
	// goes on to end.
	conn, teardown, err := g.channel.GetAppClient()
	if err != nil {
		return fmt.Errorf("error while getting app client: %w", err)
	}
	defer teardown(false)

	clientV1 := rtv1.NewAppCallbackClient(conn)

	ctx, envelope, span, err := pubsub.GRPCEnvelopeFromSubscriptionMessage(ctx, msg, log, g.tracingSpec)
	if err != nil {
		return err
	}

	if span != nil {
		// Nothing between here and the app call returns early, so this is a
		// guarantee for future edits rather than a fix for a path that leaks
		// today. Ending a span twice is a no-op, so the path that has a
		// response still sets the status first.
		defer span.End()
	}

	ctx = invokev1.WithCustomGRPCMetadata(ctx, msg.Metadata)
	ctx = g.channel.AddAppTokenToContext(ctx)

	start := time.Now()
	res, err := clientV1.OnTopicEvent(ctx, envelope)
	elapsed := diag.ElapsedSince(start)

	if span != nil {
		m := diag.ConstructSubscriptionSpanAttributes(envelope.GetTopic())
		diag.AddAttributesToSpan(span, m)
		diag.UpdateSpanStatusFromGRPCError(span, err)
		span.End()
	}

	if err != nil {
		errStatus, hasErrStatus := status.FromError(err)
		if hasErrStatus && (errStatus.Code() == codes.Unimplemented) {
			// DROP
			log.Warnf("non-retriable error returned from app while processing pub/sub event %v: %s", cloudEvent[contribpubsub.IDField], err)
			diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, msg.PubSub, strings.ToLower(string(contribpubsub.Drop)), "", msg.Topic, elapsed)

			return nil
		}

		details := ""
		if hasErrStatus && isAppReturnedGRPCStatus(errStatus.Code()) {
			details = errStatus.Message()
		}
		err = fmt.Errorf("error returned from app while processing pub/sub event %v: %w", cloudEvent[contribpubsub.IDField],
			pubsub.NewMessageError(rterrors.NewRetriable(err), details))
		log.Debug(err)
		diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, msg.PubSub, strings.ToLower(string(contribpubsub.Retry)), "", msg.Topic, elapsed)

		// return error status code for resiliency to decide on retry
		// TODO: Update types to uint32
		//nolint:gosec
		if hasErrStatus {
			return resiliency.NewCodeError(int32(errStatus.Code()), err)
		}

		// on error from application, return error for redelivery of event
		return err
	}

	switch res.GetStatus() {
	case rtv1.TopicEventResponse_SUCCESS: //nolint:nosnakecase
		// on uninitialized status, this is the case it defaults to as an uninitialized status defaults to 0 which is
		// success from protobuf definition
		diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, msg.PubSub, strings.ToLower(string(contribpubsub.Success)), "", msg.Topic, elapsed)
		return nil
	case rtv1.TopicEventResponse_RETRY: //nolint:nosnakecase
		diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, msg.PubSub, strings.ToLower(string(contribpubsub.Retry)), "", msg.Topic, elapsed)
		return fmt.Errorf("RETRY status returned from app while processing pub/sub event %v: %w", cloudEvent[contribpubsub.IDField],
			pubsub.NewMessageError(rterrors.NewRetriable(nil), res.GetMessage()))
	case rtv1.TopicEventResponse_DROP: //nolint:nosnakecase
		log.Warnf("DROP status returned from app while processing pub/sub event %v", cloudEvent[contribpubsub.IDField])
		diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, msg.PubSub, strings.ToLower(string(contribpubsub.Drop)), strings.ToLower(string(contribpubsub.Success)), msg.Topic, elapsed)

		return pubsub.NewMessageDroppedError(res.GetMessage())
	}

	// Consider unknown status field as error and retry
	diag.DefaultComponentMonitoring.PubsubIngressEvent(ctx, msg.PubSub, strings.ToLower(string(contribpubsub.Retry)), "", msg.Topic, elapsed)

	return fmt.Errorf("unknown status returned from app while processing pub/sub event %v, status: %v, err: %w", cloudEvent[contribpubsub.IDField], res.GetStatus(),
		pubsub.NewMessageError(rterrors.NewRetriable(nil), res.GetMessage()))
}

// isAppReturnedGRPCStatus reports whether the code is likely from the app
// rather than a local transport/deadline failure produced by grpc-go or daprd.
func isAppReturnedGRPCStatus(code codes.Code) bool {
	switch code {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return false
	default:
		return true
	}
}

// DeliverBulk publishes bulk message to a subscriber using gRPC and takes care
// of corresponding responses.
func (g *grpc) DeliverBulk(ctx context.Context, req *postman.DeliverBulkRequest) error {
	bscData := *req.BulkSubCallData
	psm := req.BulkSubMsg
	bulkResponses := req.BulkResponses

	items := make([]*rtv1.TopicEventBulkRequestEntry, len(psm.PubSubMessages))

	// This attempt may carry only some of the bulk message's entries, so look
	// them up by ID rather than by their index in the whole message. An entry
	// is removed once the app answers for it, leaving those it did not.
	attemptMsgs := make(map[string]todo.Message, len(psm.PubSubMessages))
	for i, pubSubMsg := range psm.PubSubMessages {
		entry := pubSubMsg.Entry

		item, err := pubsub.FetchEntry(req.RawPayload, entry, psm.PubSubMessages[i].CloudEvent)
		if err != nil {
			bscData.BulkSubDiag.AddStatusCount(contribpubsub.Retry, 1)

			todo.AddBulkResponseEntry(bulkResponses, entry.EntryId, err)

			continue
		}

		items[i] = item
		attemptMsgs[entry.EntryId] = pubSubMsg
	}

	uuidObj, err := uuid.NewRandom()
	if err != nil {
		return fmt.Errorf("failed to generate UUID: %w", err)
	}

	envelope := &rtv1.TopicEventBulkRequest{
		Id:         uuidObj.String(),
		Entries:    items,
		Metadata:   psm.Metadata,
		Topic:      psm.Topic,
		PubsubName: psm.Pubsub,
		Type:       contribpubsub.DefaultBulkEventType,
		Path:       psm.Path,
	}

	spans := make([]trace.Span, len(psm.PubSubMessages))
	n := 0

	for _, pubSubMsg := range psm.PubSubMessages {
		// A zero parent starts a new root span, so an entry delivered without
		// inbound trace context is still traced.
		sc := pubsub.ParentSpanContextFromCloudEvent(pubSubMsg.CloudEvent, log)

		// no ops if trace is off. The returned context is discarded: each entry
		// gets its own span and the batch is delivered under one call.
		_, span := diag.StartInternalCallbackSpan(ctx, "pubsub/"+psm.Topic, sc, g.tracingSpec)
		if span != nil {
			spans[n] = span
			n++
		}
	}

	spans = spans[:n]
	defer todo.EndSpans(spans)

	ctx = invokev1.WithCustomGRPCMetadata(ctx, psm.Metadata)
	ctx = g.channel.AddAppTokenToContext(ctx)

	conn, teardown, err := g.channel.GetAppClient()
	if err != nil {
		return fmt.Errorf("error while getting app client: %w", err)
	}
	defer teardown(false)
	clientV1 := rtv1.NewAppCallbackClient(conn)
	clientAlpha := rtv1.NewAppCallbackAlphaClient(conn)

	var (
		res     *rtv1.TopicEventBulkResponse
		elapsed float64
	)

	call := func(fn func(context.Context, *rtv1.TopicEventBulkRequest, ...grpclib.CallOption) (*rtv1.TopicEventBulkResponse, error)) (*rtv1.TopicEventBulkResponse, error) {
		start := time.Now()

		var resp *rtv1.TopicEventBulkResponse

		resp, err = fn(ctx, envelope)
		elapsed = diag.ElapsedSince(start)

		return resp, err
	}

	res, err = call(clientV1.OnBulkTopicEvent)
	if err != nil {
		if errStatus, hasErrStatus := status.FromError(err); hasErrStatus && errStatus.Code() == codes.Unimplemented {
			// fallback: to alpha if unimplemented
			log.Warnf("falling back to OnBulkTopicEventAlpha1 due to unimplemented error: %s", err)
			res, err = call(clientAlpha.OnBulkTopicEventAlpha1) //nolint:staticcheck
		}
	}

	for _, span := range spans {
		m := diag.ConstructSubscriptionSpanAttributes(envelope.GetTopic())
		diag.AddAttributesToSpan(span, m)
		diag.UpdateSpanStatusFromGRPCError(span, err)
	}

	if err != nil {
		errStatus, hasErrStatus := status.FromError(err)
		if hasErrStatus && (errStatus.Code() == codes.Unimplemented) {
			// DROP
			log.Warnf("non-retriable error returned from app while processing bulk pub/sub event: %s", err)

			bscData.BulkSubDiag.AddStatusCount(contribpubsub.Drop, int64(len(psm.PubSubMessages)))
			bscData.BulkSubDiag.SetElapsed(elapsed)

			todo.PopulateBulkSubscribeResponsesWithError(psm, bulkResponses, nil)

			return nil
		}

		details := ""
		if hasErrStatus && isAppReturnedGRPCStatus(errStatus.Code()) {
			details = errStatus.Message()
		}
		entryErr := pubsub.NewMessageError(err, details)
		// Keep the master prefix on every entry so components and logs still
		// see "error returned from app..." when details are empty (feature off).
		err = fmt.Errorf("error returned from app while processing bulk pub/sub event: %w", entryErr)
		log.Debug(err)

		bscData.BulkSubDiag.AddStatusCount(contribpubsub.Retry, int64(len(psm.PubSubMessages)))
		bscData.BulkSubDiag.SetElapsed(elapsed)

		todo.PopulateBulkSubscribeResponsesWithError(psm, bulkResponses, err)

		// return error status code for resiliency to decide on retry
		if hasErrStatus {
			// TODO: Update types to uint32
			//nolint:gosec
			return resiliency.NewCodeError(int32(errStatus.Code()), err)
		}

		// on error from application, return error for redelivery of event
		return err
	}

	hasAnyError := false

	for _, response := range res.GetStatuses() {
		entryID := response.GetEntryId()
		if msg, ok := attemptMsgs[entryID]; ok {
			delete(attemptMsgs, entryID)

			switch response.GetStatus() {
			case rtv1.TopicEventResponse_SUCCESS: //nolint:nosnakecase
				// on uninitialized status, this is the case it defaults to as an uninitialized status defaults to 0 which is
				// success from protobuf definition
				bscData.BulkSubDiag.AddStatusCount(contribpubsub.Success, 1)
				todo.AddBulkResponseEntry(bulkResponses, entryID, nil)
			case rtv1.TopicEventResponse_RETRY: //nolint:nosnakecase
				bscData.BulkSubDiag.AddStatusCount(contribpubsub.Retry, 1)
				todo.AddBulkResponseEntry(bulkResponses, entryID,
					pubsub.NewMessageError(fmt.Errorf("RETRY status returned from app while processing pub/sub event for entry id: %v", entryID), response.GetMessage()))

				hasAnyError = true
			case rtv1.TopicEventResponse_DROP: //nolint:nosnakecase
				log.Warnf("DROP status returned from app while processing pub/sub event for entry id: %v", entryID)

				bscData.BulkSubDiag.AddStatusCount(contribpubsub.Drop, 1)
				todo.AddBulkResponseEntry(bulkResponses, entryID, nil)

				if req.DeadLetterTopic != "" {
					_ = g.sendToDeadLetter(ctx, bscData.PsName, &contribpubsub.NewMessage{
						Data:        msg.Entry.Event,
						Topic:       bscData.Topic,
						Metadata:    msg.Entry.Metadata,
						ContentType: &msg.Entry.ContentType,
					}, req.DeadLetterTopic, response.GetMessage(), req.DeadLetterErrorDetails)
				}
			default:
				// Consider unknown status field as error and retry
				bscData.BulkSubDiag.AddStatusCount(contribpubsub.Retry, 1)
				todo.AddBulkResponseEntry(bulkResponses, entryID,
					pubsub.NewMessageError(fmt.Errorf("unknown status returned from app while processing pub/sub event  for entry id %v: %v", entryID, response.GetStatus()), response.GetMessage()))

				hasAnyError = true
			}
		} else {
			log.Warnf("Invalid entry id received from app while processing pub/sub event %v: not in this delivery, or already answered", entryID)
			continue
		}
	}

	for _, item := range psm.PubSubMessages {
		if _, ok := attemptMsgs[item.Entry.EntryId]; ok {
			todo.AddBulkResponseEntry(bulkResponses, item.Entry.EntryId,
				fmt.Errorf("response not received, RETRY required while processing bulk subscribe event for entry id: %v", item.Entry.EntryId),
			)

			hasAnyError = true
			bscData.BulkSubDiag.AddStatusCount(contribpubsub.Retry, 1)
		}
	}

	bscData.BulkSubDiag.SetElapsed(elapsed)

	if hasAnyError {
		return errors.New("few message(s) have failed during bulk subscribe operation")
	} else {
		return nil
	}
}

func (g *grpc) sendToDeadLetter(ctx context.Context, name string, msg *contribpubsub.NewMessage, deadLetterTopic string, errorDetails string, cfg pubsub.DeadLetterErrorDetailsConfig) error {
	req := &contribpubsub.PublishRequest{
		Data:        msg.Data,
		PubsubName:  name,
		Topic:       deadLetterTopic,
		Metadata:    msg.Metadata,
		ContentType: msg.ContentType,
	}
	// Skip the DLQ publish if the parent was explicitly canceled (e.g.
	// shutdown); detaching the deadline below would otherwise let this block
	// for up to deadLetterPublishTimeout during shutdown. See the matching
	// helper in pkg/runtime/subscription/subscription.go for why an inherited
	// inbound-handler deadline cannot be used for the publish itself.
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deadLetterPublishTimeout)
	defer cancel()

	// Bulk delivery always treats non-raw entries as structured CloudEvents,
	// matching EnrichDeadLetterBulkEntry.
	err := pubsub.PublishDeadLetter(pubCtx, req, errorDetails, cfg, false,
		func(ctx context.Context, r *contribpubsub.PublishRequest) error {
			return g.adapter.Publish(ctx, r, pubsub.TransportModeGRPC)
		})
	if err != nil {
		log.Errorf("error sending message to dead letter, origin topic: %s dead letter topic %s err: %v", msg.Topic, deadLetterTopic, err)
		return err
	}

	return nil
}
