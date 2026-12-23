/*
Copyright 2023 The Dapr Authors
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
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/pkg/api/http/consts"
	"github.com/dapr/dapr/pkg/api/http/endpoints"
	"github.com/dapr/dapr/pkg/diagnostics"
	diagConsts "github.com/dapr/dapr/pkg/diagnostics/consts"
	"github.com/dapr/dapr/pkg/messages"
	"github.com/dapr/dapr/pkg/messages/errorcodes"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/sse"
)

// directMessagingSpanData is the data passed by the onDirectMessage endpoint to the tracing middleware
type directMessagingSpanData struct {
	// Target app ID
	AppID string
	// Method invoked
	Method string
}

func appendDirectMessagingSpanAttributes(r *http.Request, m map[string]string) {
	endpointData, _ := r.Context().Value(endpoints.EndpointCtxKey{}).(*endpoints.EndpointCtxData)
	if endpointData != nil && endpointData.SpanData != nil {
		spanData, _ := endpointData.SpanData.(*directMessagingSpanData)
		if spanData != nil {
			m[diagConsts.GrpcServiceSpanAttributeKey] = "ServiceInvocation"
			m[diagConsts.NetPeerNameSpanAttributeKey] = spanData.AppID
			m[diagConsts.DaprAPISpanNameInternal] = "CallLocal/" + spanData.AppID + "/" + spanData.Method
		}
	}
}

func directMessagingMethodNameFn(r *http.Request) string {
	endpointData, _ := r.Context().Value(endpoints.EndpointCtxKey{}).(*endpoints.EndpointCtxData)
	if endpointData != nil && endpointData.SpanData != nil {
		spanData, _ := endpointData.SpanData.(*directMessagingSpanData)
		if spanData != nil {
			return "InvokeService/" + spanData.AppID
		}
	}

	return "InvokeService"
}

func (a *api) constructDirectMessagingEndpoints() []endpoints.Endpoint {
	return []endpoints.Endpoint{
		{
			// No method is defined here to match any method
			Methods: []string{},
			Route:   "invoke/*",
			// This is the fallback route for when no other method is matched by the router
			Version: apiVersionV1,
			Group: &endpoints.EndpointGroup{
				Name:                 endpoints.EndpointGroupServiceInvocation,
				Version:              endpoints.EndpointGroupVersion1,
				AppendSpanAttributes: appendDirectMessagingSpanAttributes,
				MethodName:           directMessagingMethodNameFn,
			},
			Handler: a.onDirectMessage,
			Settings: endpoints.EndpointSettings{
				Name:       "InvokeService",
				IsFallback: true,
			},
		},
	}
}

func (a *api) onDirectMessage(w http.ResponseWriter, r *http.Request) {
	// Use Path (decoded) rather than RawPath so that percent-encoded characters
	// are resolved before method extraction. This ensures the method string
	// used for ACL evaluation and dispatch is the decoded canonical form.
	targetID, invokeMethodName := findTargetIDAndMethod(r.URL.Path, r.Header)
	if targetID == "" {
		respondWithError(w, messages.ErrDirectInvokeNoAppID)
		return
	}

	// Store target and method as values in the context so they can be picked up by the tracing library
	endpointData, _ := r.Context().Value(endpoints.EndpointCtxKey{}).(*endpoints.EndpointCtxData)
	if endpointData != nil {
		endpointData.SpanData = &directMessagingSpanData{
			AppID:  targetID,
			Method: invokeMethodName,
		}
	}

	verb := strings.ToUpper(r.Method)
	if a.directMessaging == nil {
		respondWithError(w, messages.ErrDirectInvokeNotReady)
		return
	}

	var policyDef *resiliency.PolicyDefinition
	switch {
	case strings.HasPrefix(targetID, "http://") || strings.HasPrefix(targetID, "https://"):
		policyDef = a.universal.Resiliency().EndpointPolicy(targetID, targetID+"/"+invokeMethodName)

	case a.isHTTPEndpoint(targetID):
		// http endpoint CRD resource is detected being used for service invocation
		baseURL := a.getBaseURL(targetID)
		policyDef = a.universal.Resiliency().EndpointPolicy(targetID, targetID+":"+baseURL)

	default:
		// regular service to service invocation
		policyDef = a.universal.Resiliency().EndpointPolicy(targetID, targetID+":"+invokeMethodName)
	}

	req := invokev1.NewInvokeMethodRequest(invokeMethodName).
		WithHTTPExtension(verb, r.URL.RawQuery).
		WithRawData(r.Body).
		WithContentType(r.Header.Get("content-type")).
		// Save headers to internal metadata
		WithHTTPHeaders(r.Header)
	// For streaming requests (chunked transfer / unknown content length),
	// disable replay to prevent buffering the entire body in memory.
	// ContentLength is -1 when Transfer-Encoding is chunked or Content-Length is absent.
	if r.ContentLength < 0 {
		req.SetStreamingRequest()
	}
	if policyDef != nil {
		req.WithReplay(policyDef.HasRetries())
	}
	defer req.Close()

	policyRunner := resiliency.NewRunnerWithOptions(
		r.Context(), policyDef,
		resiliency.RunnerOpts[*invokev1.InvokeMethodResponse]{
			Disposer: resiliency.DisposerCloser[*invokev1.InvokeMethodResponse],
		},
	)
	stream := &invocationResponseWriter{ResponseWriter: w}
	// The HTTP channel can stream SSE directly to the caller.
	if _, ok := w.(http.Flusher); ok {
		req.WithHTTPResponseWriter(stream)
	}
	// Since we don't want to return the actual error, we have to extract several things in order to construct our response.
	resp, err := policyRunner(func(ctx context.Context) (*invokev1.InvokeMethodResponse, error) {
		// A policy timeout can trigger a retry while the first attempt is still streaming.
		if !stream.pending() {
			return nil, backoff.Permanent(errors.New("response already started"))
		}
		rResp, rErr := a.directMessaging.Invoke(ctx, targetID, req)
		if rErr != nil {
			// Allowlist policies that are applied on the callee side can return a Permission Denied error.
			// For everything else, treat it as a gRPC transport error
			apiErr := messages.ErrDirectInvoke.WithFormat(targetID, rErr)
			invokeErr := invokeError{
				statusCode: apiErr.HTTPCode(),
				msg:        apiErr.JSONErrorValue(),
			}

			if status.Code(rErr) == codes.PermissionDenied {
				invokeErr.statusCode = invokev1.HTTPStatusFromCode(codes.PermissionDenied)
			}

			// A streamed request cannot be replayed, and a direct SSE response
			// cannot be restarted once the channel has claimed the writer.
			if req.IsStreamingRequest() || !stream.pending() {
				return rResp, backoff.Permanent(invokeErr)
			}

			return rResp, invokeErr
		}

		if rResp == nil {
			// Downstream channel handled and finalized the response, don't do anything
			return nil, nil
		}

		defer rResp.Close()

		// Construct response if not HTTP
		resStatus := rResp.Status()
		// The status is set by the invoked app or its sidecar. WriteHeader
		// panics on a code it cannot write. A code under 100 is never an HTTP
		// response (see IsHTTPResponse): it is mapped as a gRPC code below.
		if resStatus == nil || resStatus.GetCode() > 999 {
			return rResp, invokeError{
				statusCode: http.StatusInternalServerError,
				msg:        NewErrorResponse(errorcodes.CommonMalformedResponse, fmt.Sprintf("invoked app returned an invalid status code: %d", resStatus.GetCode())).JSONErrorValue(),
			}
		}
		// Body forwarded to the caller, and whether it is a non-2xx body that
		// was too large to buffer and is therefore streamed without a retry.
		var (
			reader            io.Reader
			errorBodyTooLarge bool
		)
		if !rResp.IsHTTPResponse() {
			// TODO: Update type to use int32
			//nolint:gosec
			statusCode := int32(invokev1.HTTPStatusFromCode(codes.Code(resStatus.GetCode())))
			if statusCode != http.StatusOK {
				// Close the response to replace the body
				_ = rResp.Close()
				var body []byte
				body, rErr = invokev1.ProtobufToJSON(resStatus)
				rResp.WithRawDataBytes(body)
				resStatus.Code = statusCode
				if rErr != nil {
					return rResp, invokeError{
						statusCode: http.StatusInternalServerError,
						msg:        NewErrorResponse(errorcodes.CommonMalformedResponse, rErr.Error()).JSONErrorValue(),
					}
				}
			} else {
				resStatus.Code = statusCode
			}
		} else if !req.IsStreamingRequest() && (resStatus.GetCode() < 200 || resStatus.GetCode() > 399) {
			// Non-streaming request with non-2xx response: buffer the
			// error response body for the resiliency policy to evaluate
			// and potentially retry.
			// The body is produced by the invoked app, so buffer at most
			// maxRequestBodySize bytes of it. A larger body is streamed to
			// the caller below instead (as for streaming requests) and is
			// not retried, so that a callee cannot grow this sidecar's
			// memory without bound.
			reader = rResp.RawData()
			msg, tooLarge := readAtMost(reader, a.maxRequestBodySize)
			if !tooLarge {
				return rResp, resiliency.NewCodeError(resStatus.GetCode(), codeError{
					headers:     rResp.Headers(),
					statusCode:  int(resStatus.GetCode()),
					msg:         msg,
					contentType: rResp.ContentType(),
				})
			}
			reader = io.MultiReader(bytes.NewReader(msg), reader)
			errorBodyTooLarge = true
		}
		// For streaming requests with non-2xx responses, retries are
		// impossible so we fall through to stream the response directly
		// to the caller.

		// Keep the attempt context alive while copying the response.
		if !stream.start(ctx) {
			return rResp, backoff.Permanent(errors.New("already completed"))
		}

		statusCode := int(resStatus.GetCode())
		failed := statusCode < 200 || statusCode > 399
		_, canFlush := w.(http.Flusher)
		// Without a flusher, forward upstream failures as ordinary HTTP responses
		// so the caller and circuit breaker both see the original status.
		isSSE := sse.IsSSEHttpRequest(r) && (canFlush || !failed)
		if isSSE && !canFlush {
			defer stream.endWrite()
			return nil, sse.FlushSSEResponse(ctx, w, nil)
		}

		headers := rResp.Headers()
		if len(headers) > 0 {
			invokev1.InternalMetadataToHTTPHeader(r.Context(), headers, w.Header().Add)
		}

		if ct := rResp.ContentType(); ct != "" {
			w.Header().Set("content-type", ct)
		}

		if reader == nil {
			reader = rResp.RawData()
		}

		if isSSE {
			sse.AddSSEHeaders(w)
		}
		w.WriteHeader(statusCode)
		stream.endWrite()
		if !isSSE {
			// Use a flushing writer to ensure each chunk is sent to the
			// client immediately. Without this, Go's HTTP server buffers
			// the response in a 4KB bufio.Writer, preventing true
			// streaming for chunked responses.
			dst := io.Writer(stream)
			if canFlush {
				dst = &flushWriter{w: stream, f: stream}
			}
			_, rErr = io.Copy(dst, reader)
			if rErr != nil {
				// Do not return rResp here, we already have a deferred `Close` call on it
				return nil, backoff.Permanent(rErr)
			}
		} else {
			if sseErr := sse.FlushSSEResponse(r.Context(), stream, reader); sseErr != nil {
				return nil, backoff.Permanent(sseErr)
			}
		}

		// For streaming requests (or error bodies too large to buffer)
		// with non-2xx responses, return a permanent CodeError so circuit
		// breakers count the failure.
		// The response has already been written to the caller above.
		// "Permanent" prevents retries (which are impossible for
		// streaming requests anyway), and the error handler sees
		// the response has started and will not write it again.
		if (req.IsStreamingRequest() || errorBodyTooLarge) && failed {
			if errorBodyTooLarge {
				// As for a buffered error body.
				diagnostics.RecordErrorCode(messages.ErrDirectInvoke)
			}
			return nil, backoff.Permanent(
				//nolint:gosec
				resiliency.NewCodeError(int32(statusCode), errors.New("non-2xx response streamed to the caller")),
			)
		}

		// Do not return rResp here, we already have a deferred `Close` call on it
		return nil, nil
	})

	started := stream.close()

	// If there's no error, then everything is done already
	if err == nil {
		return
	}

	// Handle errors; successful operations are already complete
	// If the response started, headers have already been sent, so we can't send the error to the user, because:
	// headers cannot be re-sent, and adding to response body may cause corrupted data to be sent
	if started {
		// For streaming requests with non-2xx responses, a CodeError is
		// returned solely for circuit breaker accounting after the
		// response was already successfully forwarded. Use debug level
		// since this is expected behavior, not a failure.
		var resCodeErr resiliency.CodeError
		if errors.As(err, &resCodeErr) {
			log.Debugf("HTTP service invocation completed with non-success status: %v", err)
		} else {
			// Use Warn log here because it's the only way users are notified of the error
			log.Warnf("HTTP service invocation failed to complete with error: %v", err)
		}

		// Do nothing else, as at least some data was already sent to the client
		return
	}

	// Log with debug level and send the error to the client in the body
	log.Debugf("HTTP service invocation failed to complete with error: %v", err)

	var headersSet bool

	if resp != nil {
		resp.Close()

		// Set headers if present (if resp is not nil, they haven't been sent already)
		headers := resp.Headers()
		if len(headers) > 0 {
			invokev1.InternalMetadataToHTTPHeader(r.Context(), headers, w.Header().Add)
			headersSet = true
		}
	}

	var (
		codeErr   codeError
		invokeErr invokeError
	)
	switch {
	case errors.As(err, &codeErr):
		if len(codeErr.headers) > 0 && !headersSet {
			invokev1.InternalMetadataToHTTPHeader(r.Context(), codeErr.headers, w.Header().Add)
		}
		respondWithHTTPRawResponseAndRecordError(w, UniversalHTTPRawResponse{
			Body:        codeErr.msg,
			ContentType: codeErr.contentType,
			StatusCode:  codeErr.statusCode,
		}, codeErr.statusCode, messages.ErrDirectInvoke)
		return
	case errors.As(err, &invokeErr):
		respondWithDataAndRecordError(w, invokeErr.statusCode, invokeErr.msg, messages.ErrDirectInvoke)
		return
	default:
		respondWithError(w, messages.ErrDirectInvoke.WithFormat(targetID, err))
		return
	}
}

// findTargetIDAndMethod finds ID of the target service and method from the following three places:
// 1. HTTP header 'dapr-app-id' (path is method)
// 2. Basic auth header: `http://dapr-app-id:<service-id>@localhost:3500/<method>`
// 3. URL parameter: `http://localhost:3500/v1.0/invoke/<app-id>/method/<method>`
func findTargetIDAndMethod(reqPath string, headers http.Header) (targetID string, method string) {
	if appID := headers.Get(consts.DaprAppIDHeader); appID != "" {
		targetID, method = appID, strings.TrimPrefix(path.Clean(reqPath), "/")
		// Delete the header as it should not be passed forward with the request and is only used by the Dapr API
		headers.Del(consts.DaprAppIDHeader)
		return targetID, method
	}

	if auth := headers.Get("Authorization"); strings.HasPrefix(auth, "Basic ") {
		if s, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic ")); err == nil {
			pair := strings.Split(string(s), ":")
			if len(pair) == 2 && strings.EqualFold(pair[0], consts.DaprAppIDHeader) {
				return pair[1], strings.TrimPrefix(path.Clean(reqPath), "/")
			}
		}
	}

	// If we're here, the handler was probably invoked with /v1.0/invoke/ (or the invocation is invalid, missing the app id provided as header or Basic auth)
	// However, we are not relying on wildcardParam because the URL may have been sanitized to remove `//``, so `http://` would have been turned into `http:/`
	// First, check to make sure that the path has the prefix
	if idx := pathHasPrefix(reqPath, apiVersionV1, "invoke"); idx > 0 {
		reqPath = reqPath[idx:]

		// Scan to find app ID and method
		// Matches `<appid>/method/<method>`.
		// Examples:
		// - `appid/method/mymethod`
		// - `http://example.com/method/mymethod`
		// - `https://example.com/method/mymethod`
		// - `http%3A%2F%2Fexample.com/method/mymethod`
		if idx = strings.Index(reqPath, "/method/"); idx > 0 {
			targetID := reqPath[:idx]
			method := path.Clean(reqPath[(idx + len("/method/")):])
			if method == "." {
				method = ""
			}
			if t, _ := url.QueryUnescape(targetID); t != "" {
				targetID = t
			}
			return targetID, method
		}
	}

	return "", ""
}

// Returns true if a path has the parts as prefix (and a trailing slash), and returns the index of the first byte after the prefix (and after any trailing slashes).
func pathHasPrefix(path string, prefixParts ...string) int {
	pl := len(path)
	ppl := len(prefixParts)
	if pl == 0 {
		return -1
	}

	var i, start, found int
	//nolint:intrange
	for i = 0; i < pl; i++ {
		if path[i] != '/' {
			if found >= ppl {
				return i
			}
			continue
		}

		if i-start > 0 {
			if path[start:i] == prefixParts[found] {
				found++
			} else {
				return -1
			}
		}
		start = i + 1
	}
	if found >= ppl {
		return i
	}
	return -1
}

func (a *api) isHTTPEndpoint(appID string) bool {
	endpoint, ok := a.universal.CompStore().GetHTTPEndpoint(appID)
	return ok && endpoint.Name == appID
}

// getBaseURL takes an app id and checks if the app id is an HTTP endpoint CRD.
// It returns the baseURL if found.
func (a *api) getBaseURL(targetAppID string) string {
	endpoint, ok := a.universal.CompStore().GetHTTPEndpoint(targetAppID)
	if ok && endpoint.Name == targetAppID {
		return endpoint.Spec.BaseURL
	}
	return ""
}

// readAtMost reads r until EOF, or until more than limit bytes have been
// read if limit is positive, in which case tooLarge is true and the rest of
// r is left unread. A limit of zero or less means no limit.
func readAtMost(r io.Reader, limit int64) (data []byte, tooLarge bool) {
	if limit <= 0 {
		data, _ = io.ReadAll(r)
		return data, false
	}
	data, _ = io.ReadAll(io.LimitReader(r, limit+1))
	return data, int64(len(data)) > limit
}

type invokeError struct {
	statusCode int
	msg        []byte
}

func (ie invokeError) Error() string {
	return fmt.Sprintf("invokeError (statusCode='%d') msg='%v'", ie.statusCode, string(ie.msg))
}

// Only the attempt that starts the response may write to it. The mutex
// protects the lifecycle, never a network operation or a response body read.
type invocationResponseWriter struct {
	http.ResponseWriter
	mu      sync.Mutex
	started bool
	closed  bool
	writing bool
	done    chan struct{}
}

// Serialize retry admission with the previous attempt's cancellation check.
func (w *invocationResponseWriter) pending() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.started && !w.closed
}

func (w *invocationResponseWriter) start(ctx context.Context) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx.Err() != nil || w.started || w.closed {
		return false
	}
	w.started = true
	w.writing = true
	return true
}

// StartSSE commits the headers and the first available bytes together. A
// timeout between them must not leave the caller with an empty 200 response.
func (w *invocationResponseWriter) StartSSE(ctx context.Context, setHeaders func(http.Header), first []byte) error {
	if !w.start(ctx) {
		return context.Canceled
	}
	defer w.endWrite()
	setHeaders(w.Header())
	w.WriteHeader(http.StatusOK)
	if len(first) == 0 {
		return nil
	}
	if _, err := w.ResponseWriter.Write(first); err != nil {
		return err
	}
	w.ResponseWriter.(http.Flusher).Flush()
	return nil
}

func (w *invocationResponseWriter) beginWrite() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started || w.closed || w.writing {
		return false
	}
	w.writing = true
	return true
}

func (w *invocationResponseWriter) endWrite() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writing = false
	if w.done != nil {
		close(w.done)
	}
}

// close revokes access to the writer and reports whether headers were committed.
func (w *invocationResponseWriter) close() bool {
	w.mu.Lock()
	w.closed = true
	started := w.started
	if !w.writing {
		w.mu.Unlock()
		return started
	}
	done := make(chan struct{})
	w.done = done
	w.mu.Unlock()

	// A write in progress may be finishing normally. An immediate deadline can
	// truncate its HTTP response. Only interrupt it if it is still blocked.
	select {
	case <-done:
		return started
	case <-time.After(10 * time.Millisecond):
	}
	controller := http.NewResponseController(w.ResponseWriter)
	err := controller.SetWriteDeadline(time.Now())
	<-done
	if err == nil {
		// net/http still needs to write the final chunk after the handler returns.
		_ = controller.SetWriteDeadline(time.Time{})
	}
	return started
}

func (w *invocationResponseWriter) Write(p []byte) (int, error) {
	if !w.beginWrite() {
		return 0, context.Canceled
	}
	defer w.endWrite()
	return w.ResponseWriter.Write(p)
}

func (w *invocationResponseWriter) Flush() {
	if w.beginWrite() {
		defer w.endWrite()
		w.ResponseWriter.(http.Flusher).Flush()
	}
}

// flushWriter wraps an http.ResponseWriter and flushes after every Write
// call. This ensures chunked response data is sent to the client
// immediately rather than being buffered.
type flushWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

func (fw *flushWriter) Write(p []byte) (n int, err error) {
	n, err = fw.w.Write(p)
	if n > 0 {
		fw.f.Flush()
	}
	return
}

type codeError struct {
	statusCode  int
	msg         []byte
	headers     invokev1.DaprInternalMetadata
	contentType string
}

func (c codeError) Error() string {
	return fmt.Sprintf("received non-successful status code in response: %d", c.statusCode)
}
