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

package grpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/api/universal"
	channelhttp "github.com/dapr/dapr/pkg/channel/http"
	"github.com/dapr/dapr/pkg/messaging"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	httpMiddleware "github.com/dapr/dapr/pkg/middleware/http"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/channels"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	"github.com/dapr/kit/logger"
)

func TestCallLocalStreamSendsHeadersBeforeBody(t *testing.T) {
	tests := []struct {
		name        string
		accept      string
		contentType string
		body        string
	}{
		{
			name:        "non-SSE response",
			accept:      "*/*",
			contentType: "text/plain",
			body:        "hello",
		},
		{
			name:        "SSE response",
			accept:      "text/event-stream",
			contentType: "text/event-stream",
			body:        "data: 1\n\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() {
				releaseOnce.Do(func() { close(release) })
			}

			appServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.Header().Set("X-Test-Header", "present")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-release
				_, _ = w.Write([]byte(tc.body))
				w.(http.Flusher).Flush()
			}))
			t.Cleanup(func() {
				unblock()
				appServer.Close()
			})

			appChannel, err := channelhttp.CreateHTTPChannel(channelhttp.ChannelConfiguration{
				Client:     appServer.Client(),
				CompStore:  compstore.New(),
				Endpoint:   appServer.URL,
				Middleware: httpMiddleware.New().BuildPipelineFromSpec("test", nil),
			})
			require.NoError(t, err)

			fakeAPI := &api{
				Universal: universal.New(universal.Options{
					AppID: "callee",
				}),
				logger: logger.NewLogger("test"),
				channels: new(channels.Channels).
					WithAppChannel(appChannel),
			}

			server, lis := startInternalServer(fakeAPI)
			t.Cleanup(server.Stop)
			clientConn := createTestClient(lis)
			t.Cleanup(func() { _ = clientConn.Close() })

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			t.Cleanup(cancel)

			client := internalv1pb.NewServiceInvocationClient(clientConn)
			stream, err := client.CallLocalStream(ctx)
			require.NoError(t, err)

			request := invokev1.NewInvokeMethodRequest("events").
				WithHTTPExtension(http.MethodGet, "").
				WithMetadata(map[string][]string{
					invokev1.DestinationIDHeader: {"callee"},
					"Accept":                     {tc.accept},
				})
			t.Cleanup(func() { _ = request.Close() })

			require.NoError(t, stream.Send(&internalv1pb.InternalInvokeRequestStream{
				Request: request.Proto(),
			}))
			require.NoError(t, stream.CloseSend())

			type recvResult struct {
				chunk *internalv1pb.InternalInvokeResponseStream
				err   error
			}
			first := make(chan recvResult, 1)
			go func() {
				chunk := new(internalv1pb.InternalInvokeResponseStream)
				err := stream.RecvMsg(chunk)
				first <- recvResult{chunk: chunk, err: err}
			}()

			var chunk *internalv1pb.InternalInvokeResponseStream
			select {
			case res := <-first:
				require.NoError(t, res.err)
				chunk = res.chunk
			case <-time.After(2 * time.Second):
				unblock()
				t.Fatalf("response status and headers were not sent before the first body byte")
			}

			require.NotNil(t, chunk.GetResponse())
			require.NotNil(t, chunk.GetResponse().GetStatus())
			require.Nil(t, chunk.GetPayload())
			require.Contains(t, internalHeaderValues(chunk.GetResponse().GetHeaders(), "Content-Type"), tc.contentType)
			require.Contains(t, internalHeaderValues(chunk.GetResponse().GetHeaders(), "X-Test-Header"), "present")

			unblock()

			var body bytes.Buffer
			expectedSeq := uint64(0)
			for {
				if payload := chunk.GetPayload(); payload != nil {
					seq, readErr := messaging.ReadChunk(payload, &body)
					require.NoError(t, readErr)
					require.Equal(t, expectedSeq, seq)
					expectedSeq++
				}

				next := new(internalv1pb.InternalInvokeResponseStream)
				err = stream.RecvMsg(next)
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				require.Nil(t, next.GetResponse().GetStatus(), "response status found in non-leading chunk")
				chunk = next
			}

			require.Equal(t, tc.body, body.String())
		})
	}
}

func internalHeaderValues(headers map[string]*internalv1pb.ListStringValue, key string) []string {
	for k, v := range headers {
		if strings.EqualFold(k, key) {
			return v.GetValues()
		}
	}
	return nil
}
