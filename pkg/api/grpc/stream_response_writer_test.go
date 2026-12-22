//go:build unit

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
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/kit/logger"
)

type fakeCallLocalStreamServer struct {
	internalv1pb.ServiceInvocation_CallLocalStreamServer
	sent []*internalv1pb.InternalInvokeResponseStream
}

func (f *fakeCallLocalStreamServer) Send(msg *internalv1pb.InternalInvokeResponseStream) error {
	// The writer reuses its buffer once Send returns, as gRPC has
	// serialized the message by then.
	f.sent = append(f.sent, proto.Clone(msg).(*internalv1pb.InternalInvokeResponseStream))
	return nil
}

func TestStreamResponseWriter(t *testing.T) {
	stream := new(fakeCallLocalStreamServer)
	w := &streamResponseWriter{
		stream: stream,
		header: http.Header{},
		logger: logger.NewLogger("test"),
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)

	// A flush before any data sends the status and headers on their own.
	w.Flush()
	require.Len(t, stream.sent, 1)
	assert.NotNil(t, stream.sent[0].GetResponse().GetStatus())
	assert.Equal(t, []string{"text/event-stream"}, stream.sent[0].GetResponse().GetHeaders()["Content-Type"].GetValues())
	assert.Nil(t, stream.sent[0].GetPayload())

	// A flush with nothing new sends nothing.
	w.Flush()
	require.Len(t, stream.sent, 1)

	for i, event := range []string{"data: 1\n\n", "data: 2\n\n"} {
		_, err := w.Write([]byte(event))
		require.NoError(t, err)
		w.Flush()

		require.Len(t, stream.sent, i+2)
		msg := stream.sent[i+1]
		assert.Nil(t, msg.GetResponse().GetStatus())
		assert.Nil(t, msg.GetResponse().GetHeaders())
		assert.Equal(t, event, string(msg.GetPayload().GetData()))
		// Data is numbered from 0, whether or not the headers went alone.
		assert.Equal(t, uint64(i), msg.GetPayload().GetSeq())
	}
}

func TestStreamResponseWriterFirstFlushWithData(t *testing.T) {
	stream := new(fakeCallLocalStreamServer)
	w := &streamResponseWriter{
		stream: stream,
		header: http.Header{},
		logger: logger.NewLogger("test"),
	}

	_, err := w.Write([]byte("data: 1\n\n"))
	require.NoError(t, err)
	w.Flush()

	require.Len(t, stream.sent, 1)
	assert.NotNil(t, stream.sent[0].GetResponse().GetStatus())
	assert.Equal(t, "data: 1\n\n", string(stream.sent[0].GetPayload().GetData()))
	assert.Equal(t, uint64(0), stream.sent[0].GetPayload().GetSeq())
}
