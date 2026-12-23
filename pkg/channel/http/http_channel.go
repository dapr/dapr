/*
Copyright 2021 The Dapr Authors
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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/baggage"
	"golang.org/x/net/http2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/dapr/dapr/pkg/api/http/consts"
	commonapi "github.com/dapr/dapr/pkg/apis/common"
	"github.com/dapr/dapr/pkg/apphealth"
	"github.com/dapr/dapr/pkg/channel"
	"github.com/dapr/dapr/pkg/config"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	diagConsts "github.com/dapr/dapr/pkg/diagnostics/consts"
	diagUtils "github.com/dapr/dapr/pkg/diagnostics/utils"
	"github.com/dapr/dapr/pkg/messages"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	"github.com/dapr/dapr/pkg/middleware"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	securityConsts "github.com/dapr/dapr/pkg/security/consts"
	"github.com/dapr/dapr/pkg/sse"
	streamutils "github.com/dapr/kit/streams"
)

const (
	// HTTPStatusCode is an dapr http channel status code.
	HTTPStatusCode = "http.status_code"
	httpScheme     = "http"
	httpsScheme    = "https"

	appConfigEndpoint = "/dapr/config"

	headerContentType  = "Content-Type"
	headerCacheControl = "Cache-Control"
	headerConnection   = "Connection"
	headerAccept       = "Accept"

	mimeEventStream     = "text/event-stream"
	cacheNoCache        = "no-cache"
	connectionKeepAlive = "keep-alive"
)

// Channel is an HTTP implementation of an AppChannel.
type Channel struct {
	client              *http.Client
	baseAddress         string
	ch                  chan struct{}
	compStore           *compstore.ComponentStore
	tracingSpec         *config.TracingSpec
	appHeaderToken      string
	maxResponseBodySize int
	appHealthCheckPath  string
	appHealth           *apphealth.AppHealth
	middleware          middleware.HTTP
}

// ChannelConfiguration is the configuration used to create an HTTP AppChannel.
type ChannelConfiguration struct {
	Client             *http.Client
	CompStore          *compstore.ComponentStore
	Endpoint           string
	MaxConcurrency     int
	Middleware         middleware.HTTP
	TracingSpec        *config.TracingSpec
	MaxRequestBodySize int
	TLSClientCert      string
	TLSClientKey       string
	TLSRootCA          string
	TLSRenegotiation   string
	AppAPIToken        string
}

// CreateHTTPChannel creates an HTTP AppChannel.
func CreateHTTPChannel(config ChannelConfiguration) (channel.AppChannel, error) {
	c := &Channel{
		middleware:          config.Middleware,
		client:              config.Client,
		compStore:           config.CompStore,
		baseAddress:         config.Endpoint,
		tracingSpec:         config.TracingSpec,
		appHeaderToken:      config.AppAPIToken,
		maxResponseBodySize: config.MaxRequestBodySize,
	}

	if config.MaxConcurrency > 0 {
		c.ch = make(chan struct{}, config.MaxConcurrency)
	}

	return c, nil
}

// GetAppConfig gets application config from user application
// GET http://localhost:<app_port>/dapr/config
func (h *Channel) GetAppConfig(ctx context.Context, appID string) (*config.ApplicationConfig, error) {
	req := invokev1.NewInvokeMethodRequest(appConfigEndpoint).
		WithHTTPExtension(http.MethodGet, "").
		WithContentType(invokev1.JSONContentType).
		WithMetadata(map[string][]string{
			consts.DaprAppIDHeader: {appID},
		})
	defer req.Close()

	resp, err := h.InvokeMethod(ctx, req, "")
	if err != nil {
		return nil, err
	}
	defer resp.Close()

	var config config.ApplicationConfig

	if resp.Status().GetCode() != http.StatusOK {
		return &config, nil
	}

	// Get versioning info, currently only v1 is supported.
	headers := resp.Headers()
	var version string
	if val, ok := headers["dapr-app-config-version"]; ok && len(val.GetValues()) > 0 {
		version = val.GetValues()[0]
	}

	switch version {
	case "v1":
		fallthrough
	default:
		err = json.NewDecoder(resp.RawData()).Decode(&config)
		if err != nil {
			return nil, err
		}
	}

	return &config, nil
}

// InvokeMethod invokes user code via HTTP.
func (h *Channel) InvokeMethod(ctx context.Context, req *invokev1.InvokeMethodRequest, appID string) (*invokev1.InvokeMethodResponse, error) {
	// Check if HTTP Extension is given. Otherwise, it will return error.
	httpExt := req.Message().GetHttpExtension()
	if httpExt == nil {
		return nil, status.Error(codes.InvalidArgument, "missing HTTP extension field")
	}
	// Go's net/http library does not support sending requests with the CONNECT method
	if httpExt.GetVerb() == commonv1pb.HTTPExtension_NONE || httpExt.GetVerb() == commonv1pb.HTTPExtension_CONNECT { //nolint:nosnakecase
		return nil, status.Error(codes.InvalidArgument, "invalid HTTP verb")
	}

	// If the request is for an internal endpoint, do not allow it if the app health status is not successful
	if h.baseAddress != "" && appID == "" && h.appHealth != nil && !h.appHealth.GetStatus().IsHealthy {
		return nil, status.Error(codes.Internal, messages.ErrAppUnhealthy)
	}

	switch req.APIVersion() {
	case internalv1pb.APIVersion_V1: //nolint:nosnakecase
		return h.invokeMethodV1(ctx, req, appID)
	}

	// Reject unsupported version
	return nil, status.Error(codes.Unimplemented, fmt.Sprintf("Unsupported spec version: %d", req.APIVersion()))
}

// TriggerJob sends the triggered job back to the app via HTTP.
func (h *Channel) TriggerJob(ctx context.Context, name string, data *anypb.Any) (*invokev1.InvokeMethodResponse, error) {
	// passed in from the app
	return h.sendJob(ctx, name, data)
}

func (h *Channel) constructJobRequest(ctx context.Context, name string, data *anypb.Any) (*http.Request, error) {
	var value []byte
	switch data.GetTypeUrl() {
	case "type.googleapis.com/google.protobuf.Value":
		var v structpb.Value
		err := data.UnmarshalTo(&v)
		if err != nil {
			return nil, err
		}
		if v.GetKind() != nil {
			value, err = v.MarshalJSON()
			if err != nil {
				return nil, err
			}
		}
	default:
		value = bytes.TrimSpace(data.GetValue())
	}

	uri := h.baseAddress + "/job/" + strings.TrimPrefix(name, "/")
	channelReq, err := http.NewRequestWithContext(ctx, http.MethodPost, uri, bytes.NewReader(value))
	if err != nil {
		return nil, err
	}

	channelReq.Header.Set("content-type", "application/json")

	channelReq.ContentLength = int64(len(value))

	// HTTP client needs to inject trace parent header for proper tracing stack.
	span := diagUtils.SpanFromContext(ctx)
	if span.SpanContext().HasTraceID() {
		tp := diag.SpanContextToW3CString(span.SpanContext())
		channelReq.Header.Set("traceparent", tp)
	}
	ts := diag.TraceStateToW3CString(span.SpanContext())
	if ts != "" {
		channelReq.Header.Set("tracestate", ts)
	}

	// Set any additional headers or tokens required
	if h.appHeaderToken != "" {
		channelReq.Header.Set(securityConsts.APITokenHeader, h.appHeaderToken)
	}

	return channelReq, nil
}

func (h *Channel) sendJob(ctx context.Context, name string, data *anypb.Any) (*invokev1.InvokeMethodResponse, error) {
	channelReq, err := h.constructJobRequest(ctx, name, data)
	if err != nil {
		return nil, err
	}

	if h.ch != nil {
		select {
		case h.ch <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	// Emit metric when request is sent
	diag.DefaultHTTPMonitoring.ClientRequestStarted(ctx, channelReq.Method, channelReq.URL.Path, channelReq.ContentLength)
	startRequest := time.Now()

	pr, pw := io.Pipe()
	rw := &rwRecorder{
		pw:      pw,
		readyCh: make(chan struct{}),
	}

	var handlerErr error
	contentLength := int64(-1)

	go func() {
		defer rw.signalReady()
		defer pw.Close()
		defer func() {
			if h.ch != nil {
				<-h.ch
			}
		}()

		execPipeline := h.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Send request to user application
			// (Body is closed below, but linter isn't detecting that)
			clientResp, clientErr := h.client.Do(r)
			if clientErr != nil {
				handlerErr = clientErr
			}
			if clientResp != nil {
				defer clientResp.Body.Close()
				if !validStatusCode(clientResp.StatusCode) {
					handlerErr = fmt.Errorf("response has an invalid status code: %d", clientResp.StatusCode)
					return
				}
				copyHeader(w.Header(), clientResp.Header)
				// Capture Content-Length for metrics before removing it
				// from forwarded headers, so that the upstream app's stale
				// or incorrect value is not forwarded to the caller.
				if cl := w.Header().Get("Content-Length"); cl != "" {
					if parsed, parseErr := strconv.ParseInt(cl, 10, 64); parseErr == nil {
						contentLength = parsed
					}
				}
				w.Header().Del("Content-Length")
				w.WriteHeader(clientResp.StatusCode)
				_, _ = io.Copy(w, clientResp.Body)
			}
		}))
		execPipeline.ServeHTTP(rw, channelReq)
	}()

	select {
	case <-rw.readyCh:
	case <-ctx.Done():
		pr.Close()
		return nil, ctx.Err()
	}

	elapsedMs := float64(time.Since(startRequest) / time.Millisecond)

	if handlerErr != nil {
		pr.Close()
		diag.DefaultHTTPMonitoring.ClientRequestCompleted(ctx, channelReq.Method, channelReq.URL.Path, strconv.Itoa(http.StatusInternalServerError), contentLength, elapsedMs)
		return nil, handlerErr
	}

	resp := &http.Response{
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		StatusCode:    rw.StatusCode(),
		Header:        rw.h,
		ContentLength: contentLength,
		Body:          pr,
	}
	resp.Status = fmt.Sprintf("%03d %s", resp.StatusCode, http.StatusText(resp.StatusCode))

	rsp, err := h.parseChannelResponse(resp)
	if err != nil {
		pr.Close()
		diag.DefaultHTTPMonitoring.ClientRequestCompleted(ctx, channelReq.Method, channelReq.URL.Path, strconv.Itoa(http.StatusInternalServerError), contentLength, elapsedMs)
		return nil, err
	}

	diag.DefaultHTTPMonitoring.ClientRequestCompleted(ctx, channelReq.Method, channelReq.URL.Path, strconv.Itoa(int(rsp.Status().GetCode())), contentLength, elapsedMs)

	// TODO: fix type
	//nolint:gosec
	rsp.Status().Code = int32(invokev1.CodeFromHTTPStatus(resp.StatusCode))

	return rsp, nil
}

// SetAppHealthCheckPath sets the path where to send requests for health probes.
func (h *Channel) SetAppHealthCheckPath(path string) {
	h.appHealthCheckPath = "/" + strings.TrimPrefix(path, "/")
}

// SetAppHealth sets the apphealth.AppHealth object.
func (h *Channel) SetAppHealth(ah *apphealth.AppHealth) {
	h.appHealth = ah
}

// HealthProbe performs a health probe.
func (h *Channel) HealthProbe(ctx context.Context) (*apphealth.Status, error) {
	channelReq, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseAddress+h.appHealthCheckPath, nil)
	if err != nil {
		reason := fmt.Sprintf("Failed to create request: %v", err)
		return apphealth.NewStatus(false, &reason), nil
	}

	diag.DefaultHTTPMonitoring.AppHealthProbeStarted(ctx)
	startRequest := time.Now()

	channelResp, err := h.client.Do(channelReq)

	elapsedMs := float64(time.Since(startRequest) / time.Millisecond)

	if err != nil {
		// Errors here are network-level errors, so we are not returning them as errors
		// Instead, we just return a failed probe
		diag.DefaultHTTPMonitoring.AppHealthProbeCompleted(ctx, strconv.Itoa(http.StatusInternalServerError), elapsedMs)

		reason := fmt.Sprintf("Network error: %v", err)
		return apphealth.NewStatus(false, &reason), nil
	}

	// Drain before closing
	_, _ = io.Copy(io.Discard, channelResp.Body)
	channelResp.Body.Close()

	status := channelResp.StatusCode >= 200 && channelResp.StatusCode < 300
	diag.DefaultHTTPMonitoring.AppHealthProbeCompleted(ctx, strconv.Itoa(channelResp.StatusCode), elapsedMs)

	if status {
		return apphealth.NewStatus(true, nil), nil
	}

	reason := fmt.Sprintf("Health check failed with status code: %d", channelResp.StatusCode)
	return apphealth.NewStatus(false, &reason), nil
}

func (h *Channel) invokeMethodV1(ctx context.Context, req *invokev1.InvokeMethodRequest, appID string) (*invokev1.InvokeMethodResponse, error) {
	// For HTTP/2 (h2c) transports, the response body read is tied to the
	// request context. If the caller's context is cancelled (e.g. resiliency
	// timeout or placement dissemination) after headers are received but
	// before the body is fully read through the pipe, the HTTP/2 stream is
	// reset and io.Copy from the response body fails. This causes the pipe
	// to receive 0 bytes and callers get 200 OK with empty body.
	//
	// To prevent this, we detach the HTTP request context from the caller's
	// context for h2c, and instead cancel it when the pipe reader is closed.
	// HTTP/1.1 is unaffected because TCP reads don't check the context.
	reqCtx := ctx
	var reqCancel context.CancelFunc
	if _, ok := h.client.Transport.(*http2.Transport); ok { //nolint:staticcheck
		reqCtx, reqCancel = context.WithCancel(context.WithoutCancel(ctx))
	}

	channelReq, err := h.constructRequest(reqCtx, req, appID)
	if err != nil {
		if reqCancel != nil {
			reqCancel()
		}
		return nil, err
	}

	if h.ch != nil {
		// Acquiring the max-concurrency slot must respect cancellation: a
		// caller whose context is already dead would otherwise queue on the
		// limiter forever.
		select {
		case h.ch <- struct{}{}:
		case <-ctx.Done():
			if reqCancel != nil {
				reqCancel()
			}
			return nil, ctx.Err()
		}
	}

	// Emit metric when request is sent
	diag.DefaultHTTPMonitoring.ClientRequestStarted(ctx, channelReq.Method, req.Message().GetMethod(), int64(len(req.Message().GetData().GetValue())))
	startRequest := time.Now()

	rawPR, pw := io.Pipe()
	// Wrap the pipe reader so that closing it also cancels the detached
	// request context (if any), preventing goroutine leaks from h2c
	// requests that outlive the caller's context.
	pr := wrapReadCloserWithCancel(rawPR, reqCancel)
	rw := &rwRecorder{
		pw:      pw,
		readyCh: make(chan struct{}),
	}

	var (
		isSse         bool
		handlerErr    error
		contentLength = int64(-1)
	)

	go func() {
		defer rw.signalReady()
		// Track errors from io.Copy so they propagate through the pipe
		// instead of silently returning empty body data. With HTTP/2 (h2c),
		// context cancellation resets the stream, causing body reads to fail.
		// Without error propagation, the pipe closes normally (EOF) with 0
		// bytes, and callers receive 200 OK with empty body.
		var pipeErr error
		defer func() {
			pw.CloseWithError(pipeErr)
		}()
		// Release the concurrency limiter slot when the handler goroutine
		// finishes. Because io.Pipe is synchronous (no buffer), the goroutine
		// naturally stays alive—and holds the slot—until the caller has
		// consumed (or closed) the response body.
		defer func() {
			if h.ch != nil {
				<-h.ch
			}
		}()

		execPipeline := h.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			isSse = sse.IsSSEHttpRequest(r)
			if isSse {
				r.Header.Set(headerAccept, mimeEventStream)
			}

			// Send request to user application
			// (Body is closed below, but linter isn't detecting that)
			clientResp, clientErr := h.client.Do(r)
			if clientErr != nil {
				handlerErr = clientErr
				return
			}
			if clientResp != nil {
				defer clientResp.Body.Close()
				if !validStatusCode(clientResp.StatusCode) {
					handlerErr = fmt.Errorf("response has an invalid status code: %d", clientResp.StatusCode)
					return
				}
				statusOK := clientResp.StatusCode >= 200 && clientResp.StatusCode < 300
				if isSse && req.HTTPResponseWriter() != nil && statusOK {
					callerResponseWriter := req.HTTPResponseWriter()
					// A writer shared by the attempts of an invocation gives
					// each attempt its own, which stops writing once the
					// attempt is over.
					if aw, ok := callerResponseWriter.(attemptResponseWriter); ok {
						callerResponseWriter = aw.ForAttempt(ctx)
					}
					copyHeader(callerResponseWriter.Header(), clientResp.Header)
					// Send the status and headers before the first event,
					// which can be a long time coming. Without a
					// Content-Type, net/http works one out from the first
					// bytes of the body, so the headers wait for those.
					if f, ok := callerResponseWriter.(http.Flusher); ok && callerResponseWriter.Header().Get("Content-Type") != "" {
						// WriteHeader runs the writer's hooks, such as the
						// one that adds traceparent, before the flush
						// commits the headers.
						callerResponseWriter.WriteHeader(clientResp.StatusCode)
						f.Flush()
					}
					reader := bufio.NewReader(clientResp.Body)
					handlerErr = sse.FlushSSEResponse(ctx, callerResponseWriter, reader)
					if handlerErr != nil {
						return
					}
				} else {
					copyHeader(w.Header(), clientResp.Header)
					// Capture Content-Length for metrics before removing
					// it from forwarded headers, so that the upstream
					// app's stale or incorrect value is not forwarded to
					// the caller.
					if cl := w.Header().Get("Content-Length"); cl != "" {
						if parsed, parseErr := strconv.ParseInt(cl, 10, 64); parseErr == nil {
							contentLength = parsed
						}
					}
					w.Header().Del("Content-Length")
					w.WriteHeader(clientResp.StatusCode)
					_, pipeErr = io.Copy(w, clientResp.Body)
					// If the upstream app declared a Content-Length larger
					// than the actual body, Go's HTTP client body reader
					// returns io.ErrUnexpectedEOF. The data we received is
					// still valid, so treat this as a normal completion.
					if errors.Is(pipeErr, io.ErrUnexpectedEOF) {
						pipeErr = nil
					}
				}
			}
		}))
		execPipeline.ServeHTTP(rw, channelReq)
	}()

	// Wait for response headers to be available (or the handler to finish),
	// but also honor context cancellation to avoid blocking indefinitely.
	select {
	case <-rw.readyCh:
	case <-ctx.Done():
		pr.Close()
		return nil, ctx.Err()
	}

	elapsedMs := float64(time.Since(startRequest) / time.Millisecond)

	if handlerErr != nil {
		pr.Close()
		diag.DefaultHTTPMonitoring.ClientRequestCompleted(ctx, channelReq.Method, req.Message().GetMethod(), strconv.Itoa(http.StatusInternalServerError), contentLength, elapsedMs)
		return nil, handlerErr
	}

	// A nil response means the handler streamed the SSE body straight into
	// the caller's response writer. Without one the handler wrote a regular
	// response to the recorder, which is returned like any other.
	statusOK := rw.StatusCode() >= 200 && rw.StatusCode() < 300
	if isSse && req.HTTPResponseWriter() != nil && statusOK {
		pr.Close()
		return nil, nil
	}

	// Construct the http.Response with the pipe reader as the body so data
	// streams through without buffering.
	resp := &http.Response{
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		StatusCode:    rw.StatusCode(),
		Header:        rw.h,
		ContentLength: contentLength,
		Body:          pr,
	}
	resp.Status = fmt.Sprintf("%03d %s", resp.StatusCode, http.StatusText(resp.StatusCode))

	rsp, err := h.parseChannelResponse(resp)
	if err != nil {
		pr.Close()
		diag.DefaultHTTPMonitoring.ClientRequestCompleted(ctx, channelReq.Method, req.Message().GetMethod(), strconv.Itoa(http.StatusInternalServerError), contentLength, elapsedMs)
		return nil, err
	}
	rsp.WithUnknownLength(contentLength < 0)

	diag.DefaultHTTPMonitoring.ClientRequestCompleted(ctx, channelReq.Method, req.Message().GetMethod(), strconv.Itoa(int(rsp.Status().GetCode())), contentLength, elapsedMs)

	return rsp, nil
}

func (h *Channel) constructRequest(ctx context.Context, req *invokev1.InvokeMethodRequest, appID string) (*http.Request, error) {
	// Construct app channel URI: VERB http://localhost:3000/method?query1=value1
	msg := req.Message()
	verb := msg.GetHttpExtension().GetVerb().String()
	// Defense-in-depth: resolve path traversal before building the outbound
	// URL. The caller should have already normalized via NormalizeMethod, but
	// we apply path.Clean here to guarantee no ../ reaches the target app.
	method := path.Clean(msg.GetMethod())
	if method == "." {
		method = ""
	}
	var headers []commonapi.NameValuePair

	uri := strings.Builder{}

	if appID != "" {
		// If appID includes http(s)://, use that as base URL
		// Otherwise, use baseAddress if this is an internal endpoint, or the base URL from the external endpoint configuration if external
		if strings.HasPrefix(appID, "https://") || strings.HasPrefix(appID, "http://") {
			uri.WriteString(appID)
		} else if endpoint, ok := h.compStore.GetHTTPEndpoint(appID); ok {
			uri.WriteString(endpoint.Spec.BaseURL)
			headers = endpoint.Spec.Headers
		} else {
			uri.WriteString(h.baseAddress)
		}
	} else {
		uri.WriteString(h.baseAddress)
	}

	if len(method) > 0 && method[0] != '/' {
		uri.WriteRune('/')
	}
	uri.WriteString(method)

	qs := req.EncodeHTTPQueryString()
	if qs != "" {
		uri.WriteRune('?')
		uri.WriteString(qs)
	}

	channelReq, err := http.NewRequestWithContext(ctx, verb, uri.String(), req.RawData())
	if err != nil {
		return nil, err
	}

	// Recover headers
	invokev1.InternalMetadataToHTTPHeader(ctx, req.Metadata(), channelReq.Header.Add)

	if ct := req.ContentType(); ct != "" {
		channelReq.Header.Set("content-type", ct)
	} else {
		channelReq.Header.Del("content-type")
	}

	// Configure headers from http endpoint CRD (if any)
	for _, hdr := range headers {
		channelReq.Header.Set(hdr.Name, hdr.Value.String())
	}

	// Content-Length is not forwarded by InternalMetadataToHTTPHeader
	// (to prevent stale values on rebuilt responses), so read it
	// directly from the internal metadata for outgoing requests.
	if md := req.Metadata(); md != nil {
		for k, clVal := range md {
			if strings.EqualFold(k, invokev1.ContentLengthHeader) && len(clVal.GetValues()) > 0 {
				v, err := strconv.ParseInt(clVal.GetValues()[0], 10, 64)
				if err != nil {
					return nil, err
				}
				channelReq.ContentLength = v
				break
			}
		}
	}

	// HTTP client needs to inject traceparent header for proper tracing stack.
	span := diagUtils.SpanFromContext(ctx)
	if span.SpanContext().HasTraceID() {
		tp := diag.SpanContextToW3CString(span.SpanContext())
		channelReq.Header.Set("traceparent", tp)
	}
	ts := diag.TraceStateToW3CString(span.SpanContext())
	if ts != "" {
		channelReq.Header.Set("tracestate", ts)
	}
	if b := baggage.FromContext(ctx); b.Len() > 0 {
		channelReq.Header.Set(diagConsts.BaggageHeader, b.String())
	}

	if h.appHeaderToken != "" {
		channelReq.Header.Set(securityConsts.APITokenHeader, h.appHeaderToken)
	}

	return channelReq, nil
}

func (h *Channel) parseChannelResponse(channelResp *http.Response) (*invokev1.InvokeMethodResponse, error) {
	contentType := channelResp.Header.Get("content-type")

	// Limit response body if needed
	var body io.ReadCloser
	if h.maxResponseBodySize > 0 {
		body = streamutils.LimitReadCloser(channelResp.Body, int64(h.maxResponseBodySize)<<20)
	} else {
		body = channelResp.Body
	}

	// Convert status code
	// TODO: fix type
	//nolint:gosec
	rsp := invokev1.
		NewInvokeMethodResponse(int32(channelResp.StatusCode), "", nil).
		WithHTTPHeaders(channelResp.Header).
		WithRawData(body).
		WithContentType(contentType)

	return rsp, nil
}

// attemptResponseWriter is a caller's response writer that the attempts of
// one invocation share, such as the HTTP API's for service invocation.
type attemptResponseWriter interface {
	ForAttempt(ctx context.Context) http.ResponseWriter
}

func copyHeader(dst http.Header, src http.Header) {
	// Build set of headers nominated by Connection header per RFC 7230 Section 6.1.
	connHeaders := make(map[string]struct{})
	for _, v := range src.Values("Connection") {
		for token := range strings.SplitSeq(v, ",") {
			token = strings.TrimSpace(token)
			if token != "" {
				connHeaders[http.CanonicalHeaderKey(token)] = struct{}{}
			}
		}
	}

	for k, vv := range src {
		// Strip hop-by-hop headers per RFC 7230 Section 6.1,
		// including headers nominated by the Connection header.
		if invokev1.IsHopByHopHeader(k) {
			continue
		}
		if _, ok := connHeaders[k]; ok {
			continue
		}
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

// validStatusCode reports whether code can be written to a response. The Go
// HTTP client accepts any three digit code from the server, and any integer
// over HTTP/2, but WriteHeader panics outside this range.
func validStatusCode(code int) bool {
	return code >= 100 && code <= 999
}
