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

package grpc

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/dapr/dapr/pkg/api/universal"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	runtimev1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	daprt "github.com/dapr/dapr/pkg/testing"
	encv1 "github.com/dapr/kit/schemes/enc/v1"
)

func TestCryptoAlpha1(t *testing.T) {
	compStore := compstore.New()
	compStore.AddCryptoProvider("myvault", &daprt.FakeSubtleCrypto{})
	fakeAPI := &api{
		logger: apiServerLogger,
		Universal: universal.New(universal.Options{
			Logger:     apiServerLogger,
			Resiliency: resiliency.New(nil),
			CompStore:  compStore,
		}),
	}

	// Run test server
	lis := startDaprAPIServer(t, fakeAPI, "")

	// Create gRPC test client
	clientConn := createTestClient(lis)
	defer clientConn.Close()

	client := runtimev1pb.NewDaprClient(clientConn)

	t.Run("data and options in single chunk", func(t *testing.T) {
		var enc []byte
		t.Run("encrypt", func(t *testing.T) {
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.EncryptRequest{
					Options: &runtimev1pb.EncryptRequestOptions{
						ComponentName:    "myvault",
						KeyName:          "aes-passthrough",
						KeyWrapAlgorithm: "AES",
					},
					Payload: &commonv1pb.StreamPayload{
						Seq:  0,
						Data: []byte("hello world"),
					},
				},
			}
			enc, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.NoError(t, err)
			require.True(t, bytes.HasPrefix(enc, []byte("dapr.io/enc/v1")))
		})

		t.Run("decrypt", func(t *testing.T) {
			stream, err := client.DecryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.DecryptRequest{
					Options: &runtimev1pb.DecryptRequestOptions{
						ComponentName: "myvault",
					},
					Payload: &commonv1pb.StreamPayload{
						Seq:  0,
						Data: enc,
					},
				},
			}
			dec, err := cryptoSendRequest(stream, send, &runtimev1pb.DecryptResponse{})
			require.NoError(t, err)
			require.Equal(t, "hello world", string(dec))
		})
	})

	t.Run("one data chunk", func(t *testing.T) {
		var enc []byte
		t.Run("encrypt", func(t *testing.T) {
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.EncryptRequest{
					Options: &runtimev1pb.EncryptRequestOptions{
						ComponentName:    "myvault",
						KeyName:          "aes-passthrough",
						KeyWrapAlgorithm: "AES",
					},
				},
				&runtimev1pb.EncryptRequest{
					Payload: &commonv1pb.StreamPayload{
						Seq:  0,
						Data: []byte("hello world"),
					},
				},
			}
			enc, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.NoError(t, err)
			require.True(t, bytes.HasPrefix(enc, []byte("dapr.io/enc/v1")))
		})

		t.Run("decrypt", func(t *testing.T) {
			stream, err := client.DecryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.DecryptRequest{
					Options: &runtimev1pb.DecryptRequestOptions{
						ComponentName: "myvault",
					},
				},
				&runtimev1pb.DecryptRequest{
					Payload: &commonv1pb.StreamPayload{
						Seq:  0,
						Data: enc,
					},
				},
			}
			dec, err := cryptoSendRequest(stream, send, &runtimev1pb.DecryptResponse{})
			require.NoError(t, err)
			require.Equal(t, "hello world", string(dec))
		})
	})

	t.Run("multiple data chunks", func(t *testing.T) {
		var enc []byte
		t.Run("encrypt", func(t *testing.T) {
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.EncryptRequest{
					Options: &runtimev1pb.EncryptRequestOptions{
						ComponentName:    "myvault",
						KeyName:          "aes-passthrough",
						KeyWrapAlgorithm: "AES",
					},
				},
				&runtimev1pb.EncryptRequest{
					Payload: &commonv1pb.StreamPayload{
						Seq:  0,
						Data: []byte("soft kitty, warm kitty, little ball of fur, "),
					},
				},
				&runtimev1pb.EncryptRequest{
					Payload: &commonv1pb.StreamPayload{
						Seq:  1,
						Data: []byte("happy kitty, sleepy kitty, purr purr purr"), //nolint:dupword
					},
				},
			}
			enc, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.NoError(t, err)
			require.True(t, bytes.HasPrefix(enc, []byte("dapr.io/enc/v1")))
		})

		t.Run("decrypt - whole header in first chunk", func(t *testing.T) {
			stream, err := client.DecryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.DecryptRequest{
					Options: &runtimev1pb.DecryptRequestOptions{
						ComponentName: "myvault",
					},
				},
				&runtimev1pb.DecryptRequest{
					Payload: &commonv1pb.StreamPayload{
						Seq: 0,
						// 180 is an arbitrary number that should fall in the middle of the first chunk, after the header (which is of variable length but in this test should not be more than 150-160 bytes)
						Data: enc[0:180],
					},
				},
				&runtimev1pb.DecryptRequest{
					Payload: &commonv1pb.StreamPayload{
						Seq:  1,
						Data: enc[180:],
					},
				},
			}
			dec, err := cryptoSendRequest(stream, send, &runtimev1pb.DecryptResponse{})
			require.NoError(t, err)
			require.Equal(t, "soft kitty, warm kitty, little ball of fur, happy kitty, sleepy kitty, purr purr purr", string(dec)) //nolint:dupword
		})

		t.Run("decrypt - header split in multiple chunks", func(t *testing.T) {
			stream, err := client.DecryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.DecryptRequest{
					Options: &runtimev1pb.DecryptRequestOptions{
						ComponentName: "myvault",
					},
					Payload: &commonv1pb.StreamPayload{
						Seq: 0,
						// This is an arbitrary number that should fall within the header. The header is usually (but not guaranteed to be) around 150 bytes
						Data: enc[0:50],
					},
				},
				&runtimev1pb.DecryptRequest{
					Payload: &commonv1pb.StreamPayload{
						Seq: 1,
						// 180 is an arbitrary number that should fall somewhere in the middle of the first chunk
						Data: enc[50:180],
					},
				},
				&runtimev1pb.DecryptRequest{
					Payload: &commonv1pb.StreamPayload{
						Seq:  2,
						Data: enc[180:],
					},
				},
			}
			dec, err := cryptoSendRequest(stream, send, &runtimev1pb.DecryptResponse{})
			require.NoError(t, err)
			require.Equal(t, "soft kitty, warm kitty, little ball of fur, happy kitty, sleepy kitty, purr purr purr", string(dec)) //nolint:dupword
		})
	})

	// This is used to encrypt a large document so we can use it for testing
	var largeEnc []byte
	t.Run("encrypt large document", func(t *testing.T) {
		largeData := make([]byte, 100<<10) // 100KB
		_, err := io.ReadFull(rand.Reader, largeData)
		require.NoError(t, err)

		stream, err := client.EncryptAlpha1(t.Context())
		require.NoError(t, err)
		defer stream.CloseSend()
		send := []runtimev1pb.CryptoRequests{
			&runtimev1pb.EncryptRequest{
				Options: &runtimev1pb.EncryptRequestOptions{
					ComponentName:    "myvault",
					KeyName:          "aes-passthrough",
					KeyWrapAlgorithm: "AES",
				},
				Payload: &commonv1pb.StreamPayload{
					Seq:  0,
					Data: largeData,
				},
			},
		}
		largeEnc, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
		require.NoError(t, err)
		require.Greater(t, len(largeEnc), len(largeData))
		require.True(t, bytes.HasPrefix(largeEnc, []byte("dapr.io/enc/v1")))
	})

	t.Run("decrypt without header", func(t *testing.T) {
		stream, err := client.DecryptAlpha1(t.Context())
		require.NoError(t, err)
		defer stream.CloseSend()
		send := []runtimev1pb.CryptoRequests{
			&runtimev1pb.DecryptRequest{
				Options: &runtimev1pb.DecryptRequestOptions{
					ComponentName: "myvault",
				},
				Payload: &commonv1pb.StreamPayload{
					Seq:  0,
					Data: []byte("foo"),
				},
			},
		}
		_, err = cryptoSendRequest(stream, send, &runtimev1pb.DecryptResponse{})
		require.Error(t, err)
		require.ErrorContains(t, err, "invalid header")
	})

	t.Run("invalid sequence number", func(t *testing.T) {
		t.Run("encrypt", func(t *testing.T) {
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.EncryptRequest{
					Options: &runtimev1pb.EncryptRequestOptions{
						ComponentName:    "myvault",
						KeyName:          "aes-passthrough",
						KeyWrapAlgorithm: "AES",
					},
					Payload: &commonv1pb.StreamPayload{
						Seq:  1, // Skipped 0
						Data: []byte("hello world"),
					},
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "invalid sequence number received: 1 (expected: 0)")
		})

		t.Run("decrypt", func(t *testing.T) {
			stream, err := client.DecryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.DecryptRequest{
					Options: &runtimev1pb.DecryptRequestOptions{
						ComponentName: "myvault",
					},
					Payload: &commonv1pb.StreamPayload{
						Seq:  1, // Skipped 0
						Data: largeEnc,
					},
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.DecryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "invalid sequence number received: 1 (expected: 0)")
		})
	})

	t.Run("options in non-leading message", func(t *testing.T) {
		t.Run("encrypt", func(t *testing.T) {
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.EncryptRequest{
					Options: &runtimev1pb.EncryptRequestOptions{
						ComponentName:    "myvault",
						KeyName:          "aes-passthrough",
						KeyWrapAlgorithm: "AES",
					},
					Payload: &commonv1pb.StreamPayload{
						Seq:  0,
						Data: []byte("hello world"),
					},
				},
				&runtimev1pb.EncryptRequest{
					Options: &runtimev1pb.EncryptRequestOptions{
						ComponentName:    "myvault",
						KeyName:          "aes-passthrough",
						KeyWrapAlgorithm: "AES",
					},
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "options found in non-leading message")
		})

		t.Run("decrypt", func(t *testing.T) {
			stream, err := client.DecryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.DecryptRequest{
					Options: &runtimev1pb.DecryptRequestOptions{
						ComponentName: "myvault",
					},
					Payload: &commonv1pb.StreamPayload{
						Seq:  0,
						Data: largeEnc,
					},
				},
				&runtimev1pb.DecryptRequest{
					Options: &runtimev1pb.DecryptRequestOptions{
						ComponentName: "myvault",
					},
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.DecryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "options found in non-leading message")
		})
	})

	t.Run("encrypt without required options", func(t *testing.T) {
		t.Run("missing options", func(t *testing.T) {
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.EncryptRequest{
					Options: nil,
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "first message does not contain the required options")
		})

		t.Run("missing component name", func(t *testing.T) {
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.EncryptRequest{
					Options: &runtimev1pb.EncryptRequestOptions{
						// ComponentName: "myvault",
						KeyName:          "aes-passthrough",
						KeyWrapAlgorithm: "AES",
					},
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "missing component name")
		})

		t.Run("missing key name", func(t *testing.T) {
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.EncryptRequest{
					Options: &runtimev1pb.EncryptRequestOptions{
						ComponentName: "myvault",
						// KeyName:       "aes-passthrough",
						KeyWrapAlgorithm: "AES",
					},
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "missing property 'keyName' in the options message")
		})

		t.Run("missing algorithm", func(t *testing.T) {
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.EncryptRequest{
					Options: &runtimev1pb.EncryptRequestOptions{
						ComponentName: "myvault",
						KeyName:       "aes-passthrough",
						// KeyWrapAlgorithm:     "AES",
					},
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "missing property 'keyWrapAlgorithm' in the options message")
		})
	})

	t.Run("decrypt without required options", func(t *testing.T) {
		t.Run("missing options", func(t *testing.T) {
			stream, err := client.DecryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.DecryptRequest{
					Options: nil,
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.DecryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "first message does not contain the required options")
		})

		t.Run("missing component name", func(t *testing.T) {
			stream, err := client.DecryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()
			send := []runtimev1pb.CryptoRequests{
				&runtimev1pb.DecryptRequest{
					Options: &runtimev1pb.DecryptRequestOptions{
						// ComponentName: "myvault",
					},
				},
			}
			_, err = cryptoSendRequest(stream, send, &runtimev1pb.EncryptResponse{})
			require.Error(t, err)
			require.ErrorContains(t, err, "missing component name")
		})
	})

	t.Run("time out while waiting for first chunk", func(t *testing.T) {
		t.Run("encrypt", func(t *testing.T) {
			start := time.Now()
			stream, err := client.EncryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()

			_, err = stream.Recv()
			require.Error(t, err)
			require.ErrorContains(t, err, "error waiting for first message")
			require.GreaterOrEqual(t, time.Since(start), cryptoFirstChunkTimeout)
		})

		t.Run("decrypt", func(t *testing.T) {
			start := time.Now()
			stream, err := client.DecryptAlpha1(t.Context())
			require.NoError(t, err)
			defer stream.CloseSend()

			_, err = stream.Recv()
			require.Error(t, err)
			require.ErrorContains(t, err, "error waiting for first message")
			require.GreaterOrEqual(t, time.Since(start), cryptoFirstChunkTimeout)
		})
	})
}

// A failed decryption must not leave the goroutine that copies the request
// into the pipe blocked, or api.Close (daprd shutdown) waits for it forever.
func TestCryptoAlpha1FailureDoesNotBlockClose(t *testing.T) {
	compStore := compstore.New()
	compStore.AddCryptoProvider("myvault", &daprt.FakeSubtleCrypto{})
	fakeAPI := &api{
		logger: apiServerLogger,
		Universal: universal.New(universal.Options{
			Logger:     apiServerLogger,
			Resiliency: resiliency.New(nil),
			CompStore:  compStore,
		}),
		closeCh: make(chan struct{}),
	}

	lis := startDaprAPIServer(t, fakeAPI, "")
	clientConn := createTestClient(lis)
	defer clientConn.Close()
	client := runtimev1pb.NewDaprClient(clientConn)

	// Decrypt reads at most one segment looking for the header, then fails.
	// The goroutine is still in the middle of writing this chunk to the pipe.
	stream, err := client.DecryptAlpha1(t.Context())
	require.NoError(t, err)
	// Sent and received on this goroutine, so the test leaves none behind.
	// The server may end the stream before the send returns, which SendMsg
	// reports as io.EOF. RecvMsg has the real error.
	err = stream.SendMsg(&runtimev1pb.DecryptRequest{
		Options: &runtimev1pb.DecryptRequestOptions{
			ComponentName: "myvault",
		},
		Payload: &commonv1pb.StreamPayload{
			Seq:  0,
			Data: make([]byte, 4*encv1.SegmentSize),
		},
	})
	if err != nil {
		require.ErrorIs(t, err, io.EOF)
	}
	err = stream.RecvMsg(&runtimev1pb.DecryptResponse{})
	require.ErrorContains(t, err, "invalid header")

	closed := make(chan error, 1)
	go func() { closed <- fakeAPI.Close() }()
	select {
	case err = <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "Close blocked on a goroutine leaked by the failed DecryptAlpha1 call")
	}
}

func TestCryptoAlpha1ClientDisconnect(t *testing.T) {
	compStore := compstore.New()
	compStore.AddCryptoProvider("myvault", &daprt.FakeSubtleCrypto{})
	fakeAPI := &api{
		logger: apiServerLogger,
		Universal: universal.New(universal.Options{
			Logger:     apiServerLogger,
			Resiliency: resiliency.New(nil),
			CompStore:  compStore,
		}),
	}

	lis := startDaprAPIServer(t, fakeAPI, "")
	clientConn := createTestClient(lis)
	defer clientConn.Close()
	client := runtimev1pb.NewDaprClient(clientConn)

	// Counts the goroutines of the encryption scheme that produce the output stream
	processing := func() int {
		buf := make([]byte, 16<<20)
		return strings.Count(string(buf[:runtime.Stack(buf, true)]), "enc/v1.processSegments(")
	}
	baseline := processing()

	// The client sends many segments, reads one response and goes away
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.EncryptAlpha1(ctx)
	require.NoError(t, err)

	sendDone := make(chan struct{})
	go func() {
		defer close(sendDone)
		chunk := make([]byte, 256<<10)
		for i := range uint64(128) {
			req := &runtimev1pb.EncryptRequest{
				Payload: &commonv1pb.StreamPayload{Seq: i, Data: chunk},
			}
			if i == 0 {
				req.Options = &runtimev1pb.EncryptRequestOptions{
					ComponentName:    "myvault",
					KeyName:          "aes-passthrough",
					KeyWrapAlgorithm: "AES",
				}
			}
			if stream.Send(req) != nil {
				return
			}
		}
	}()

	_, err = stream.Recv()
	require.NoError(t, err)
	// The header can arrive before the producer has started on the segments
	require.Eventually(t, func() bool { return processing() > baseline }, 10*time.Second, 10*time.Millisecond)

	cancel()
	<-sendDone

	require.Eventually(t, func() bool { return processing() <= baseline }, 10*time.Second, 10*time.Millisecond)
}

func cryptoSendRequest(stream grpc.ClientStream, send []runtimev1pb.CryptoRequests, recv runtimev1pb.CryptoResponses) ([]byte, error) {
	// Send messages in a background goroutine
	sendErrCh := make(chan error)
	go func() {
		var err error
		for _, msg := range send {
			err = stream.SendMsg(msg)
			if err != nil {
				sendErrCh <- fmt.Errorf("failed to send message: %w", err)
				return
			}
		}

		err = stream.CloseSend()
		if err != nil {
			sendErrCh <- fmt.Errorf("failed to close send stream: %w", err)
			return
		}

		sendErrCh <- nil
	}()

	// Receive responses
	var (
		done bool
		seq  uint64
		err  error
	)
	res := &bytes.Buffer{}
	for !done {
		recv.Reset()
		err = stream.RecvMsg(recv)
		if errors.Is(err, io.EOF) {
			err = nil
			done = true
		}
		if err != nil {
			return nil, fmt.Errorf("failed to receive message: %w", err)
		}

		payload := recv.GetPayload()
		if payload != nil {
			if payload.GetSeq() != seq {
				return nil, fmt.Errorf("expected sequence %d but got %d", seq, payload.GetSeq())
			}
			seq++

			if len(payload.GetData()) > 0 {
				_, err = res.Write(payload.GetData())
				if err != nil {
					return nil, fmt.Errorf("failed to write data into buffer: %w", err)
				}
			}
		}
	}

	// Makes sure that the send side is done too
	err = <-sendErrCh
	if err != nil {
		return nil, err
	}

	return res.Bytes(), nil
}
