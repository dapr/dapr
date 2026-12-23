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
	"sync/atomic"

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

	// For an event stream, the app channel can write the response straight
	// to w. Once it has written the status, the response is the caller's:
	// it can be neither retried nor replaced with an error.
	sw := &startedWriter{ResponseWriter: w}
	defer sw.finish()
	w = sw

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
		WithHTTPHeaders(r.Header).
		WithHTTPResponseWriter(w)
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
	success := atomic.Bool{}
	// The context of the latest attempt, for the error that ended it.
	var lastAttempt atomic.Pointer[context.Context]
	// Since we don't want to return the actual error, we have to extract several things in order to construct our response.
	resp, err := policyRunner(func(ctx context.Context) (*invokev1.InvokeMethodResponse, error) {
		// An earlier attempt, which a timeout ended, may have started the
		// response. Return what ended it, not that the response started.
		if sw.started() {
			if last := lastAttempt.Load(); last != nil && (*last).Err() != nil {
				return nil, backoff.Permanent((*last).Err())
			}
			return nil, backoff.Permanent(errResponseStarted)
		}
		lastAttempt.Store(&ctx)
		// This attempt's writes, which stop when it is over.
		aw := sw.ForAttempt(ctx)
		rResp, rErr := a.directMessaging.Invoke(ctx, targetID, req)
		if rErr != nil && sw.started() {
			return nil, backoff.Permanent(rErr)
		}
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

			// If this is a streaming request, wrap transport errors as
			// permanent to prevent the resiliency policy from retrying
			// with a consumed (empty) request body.
			if req.IsStreamingRequest() {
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

		// If we get to this point, we must consider the operation as successful, so we invoke this only once and we consider all errors returned by this to be permanent (so the policy function doesn't retry)
		// We still need to be within the policy function because if we return, the context passed to `Invoke` is canceled, so the `Copy` operation below can fail with a ContextCanceled error
		if !success.CompareAndSwap(false, true) {
			// This error will never be returned to a client but it's here to prevent retries
			return rResp, backoff.Permanent(errors.New("already completed"))
		}

		headers := rResp.Headers()
		if len(headers) > 0 {
			invokev1.InternalMetadataToHTTPHeader(r.Context(), headers, aw.Header().Add)
		}

		if ct := rResp.ContentType(); ct != "" {
			aw.Header().Set("content-type", ct)
		}

		if reader == nil {
			reader = rResp.RawData()
		}
		isSSE := sse.IsSSEHttpRequest(r)
		if isSSE {
			sse.AddSSEHeaders(aw)
		}

		statusCode := int(rResp.Status().GetCode())
		aw.WriteHeader(statusCode)

		// Send the status and headers now, before the body, whose first
		// bytes can be a long time coming in a stream. Without a
		// Content-Type, net/http works one out from the first bytes of the
		// body, so the headers wait for those.
		flusher, canFlush := aw.(http.Flusher)
		if canFlush && aw.Header().Get("Content-Type") != "" {
			flusher.Flush()
		}

		if !isSSE {
			// Use a flushing writer to ensure each chunk is sent to the
			// client immediately. Without this, Go's HTTP server buffers
			// the response in a 4KB bufio.Writer, preventing true
			// streaming for chunked responses.
			dst := io.Writer(aw)
			if canFlush {
				dst = &flushWriter{w: aw, f: flusher}
			}
			_, rErr = io.Copy(dst, reader)
			if rErr != nil {
				// Do not return rResp here, we already have a deferred `Close` call on it
				return nil, backoff.Permanent(rErr)
			}
		} else {
			sseErr := sse.FlushSSEResponse(r.Context(), aw, reader)
			if sseErr != nil {
				return nil, backoff.Permanent(sseErr)
			}
		}

		// For streaming requests (or error bodies too large to buffer)
		// with non-2xx responses, return a permanent CodeError so circuit
		// breakers count the failure.
		// The response has already been written to the caller above.
		// "Permanent" prevents retries (which are impossible for
		// streaming requests anyway), and the error handler sees
		// success==true so it won't try to write the response again.
		if (req.IsStreamingRequest() || errorBodyTooLarge) && (statusCode < 200 || statusCode > 399) {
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

	// If there's no error, then everything is done already
	if err == nil {
		return
	}

	// An attempt that a timeout ended may still be running: stop its writes,
	// and see whether it had started the response.
	started := sw.finish()
	w = sw.ResponseWriter

	// Handle errors; successful operations are already complete
	// If success is true, it means that headers have already been sent, so we can't send the error to the user, because:
	// headers cannot be re-sent, and adding to response body may cause corrupted data to be sent
	if success.Load() || started {
		// For streaming requests with non-2xx responses, a CodeError is
		// returned solely for circuit breaker accounting after the
		// response was already successfully forwarded. Use debug level
		// since this is expected behavior, not a failure.
		var resCodeErr resiliency.CodeError
		if errors.As(err, &resCodeErr) {
			log.Debugf("HTTP service invocation completed with non-success status: %v", err)
		} else {
			// An attempt that started the response itself, an event stream
			// through the app's own sidecar, failed before it finished.
			// Count it as the error it would have written.
			if !success.Load() {
				diagnostics.RecordErrorCode(messages.ErrDirectInvoke)
			}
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

// errResponseStarted stops a retry of an invocation whose response an
// earlier attempt has started.
var errResponseStarted = errors.New("the response to the caller has already started")

// startedWriter is the caller's response writer during an invocation. The
// app channel writes an event stream to it straight from the attempt, which
// a resiliency timeout can give up on while it still runs. So it records,
// safely across goroutines, whether the response has started, drops the
// writes of an attempt that is over (see ForAttempt), and drops all writes
// once the handler has finished with the response.
type startedWriter struct {
	http.ResponseWriter

	lock     sync.Mutex
	begun    bool
	finished bool
}

func (s *startedWriter) Header() http.Header         { return s.header(context.Background()) }
func (s *startedWriter) WriteHeader(code int)        { s.writeHeader(context.Background(), code) }
func (s *startedWriter) Write(b []byte) (int, error) { return s.write(context.Background(), b) }
func (s *startedWriter) Flush()                      { s.flush(context.Background()) }
func (s *startedWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// ForAttempt returns the writer of one attempt, which drops its writes once
// the attempt's context is done. The next attempt starts only after that,
// so an attempt that a timeout ended cannot start the response once its
// retry has begun. The app channel uses it for the event streams it writes.
func (s *startedWriter) ForAttempt(ctx context.Context) http.ResponseWriter {
	return &attemptWriter{s: s, ctx: ctx}
}

type attemptWriter struct {
	s   *startedWriter
	ctx context.Context
}

func (a *attemptWriter) Header() http.Header         { return a.s.header(a.ctx) }
func (a *attemptWriter) WriteHeader(code int)        { a.s.writeHeader(a.ctx, code) }
func (a *attemptWriter) Write(b []byte) (int, error) { return a.s.write(a.ctx, b) }
func (a *attemptWriter) Flush()                      { a.s.flush(a.ctx) }
func (a *attemptWriter) Unwrap() http.ResponseWriter { return a.s.ResponseWriter }

// dropped returns, with s.lock held, why a write of the attempt with
// context ctx is dropped, or nil if it is not.
func (s *startedWriter) dropped(ctx context.Context) error {
	if s.finished {
		return errResponseStarted
	}
	return ctx.Err()
}

func (s *startedWriter) header(ctx context.Context) http.Header {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.dropped(ctx) != nil {
		return http.Header{}
	}
	return s.ResponseWriter.Header()
}

func (s *startedWriter) writeHeader(ctx context.Context, code int) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.dropped(ctx) != nil {
		return
	}
	if code >= http.StatusOK || code == http.StatusSwitchingProtocols {
		s.begun = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *startedWriter) write(ctx context.Context, b []byte) (int, error) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if err := s.dropped(ctx); err != nil {
		return 0, err
	}
	s.begun = true
	return s.ResponseWriter.Write(b)
}

func (s *startedWriter) flush(ctx context.Context) {
	s.lock.Lock()
	defer s.lock.Unlock()
	if s.dropped(ctx) != nil {
		return
	}
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		s.begun = true
		f.Flush()
	}
}

// started reports whether the status has been written.
func (s *startedWriter) started() bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.begun
}

// finish drops all later writes, and reports whether the status had been
// written.
func (s *startedWriter) finish() bool {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.finished = true
	return s.begun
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
