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

package v1

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReplayableRequest(t *testing.T) {
	// Test with a 100KB message
	message := make([]byte, 100<<10)
	_, err := io.ReadFull(rand.Reader, message)
	require.NoError(t, err)

	newReplayable := func() *replayableRequest {
		rr := &replayableRequest{}
		rr.WithRawData(newReaderCloser(bytes.NewReader(message)))
		rr.SetReplay(true)
		return rr
	}

	t.Run("read once", func(t *testing.T) {
		rr := newReplayable()
		defer rr.Close()

		t.Run("first read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("rr.data is EOF", func(t *testing.T) {
			buf := make([]byte, 9)
			n, err := io.ReadFull(rr.data, buf)
			assert.Equal(t, 0, n)
			assert.Truef(t, errors.Is(err, io.EOF) || errors.Is(err, http.ErrBodyReadAfterClose), "unexpected error: %v", err)
		})

		t.Run("replay buffer is full", func(t *testing.T) {
			assert.Len(t, message, rr.replay.Len())
			read, err := io.ReadAll(bytes.NewReader(rr.replay.Bytes()))
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("close rr", func(t *testing.T) {
			err := rr.Close()
			require.NoError(t, err)
			assert.Nil(t, rr.data)
			assert.Nil(t, rr.replay)
		})
	})

	t.Run("read in full three times", func(t *testing.T) {
		rr := newReplayable()
		defer rr.Close()

		t.Run("first read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("rr.data is EOF", func(t *testing.T) {
			buf := make([]byte, 9)
			n, err := io.ReadFull(rr.data, buf)
			assert.Equal(t, 0, n)
			assert.Truef(t, errors.Is(err, io.EOF) || errors.Is(err, http.ErrBodyReadAfterClose), "unexpected error: %v", err)
		})

		t.Run("replay buffer is full", func(t *testing.T) {
			assert.Len(t, message, rr.replay.Len())
			read, err := io.ReadAll(bytes.NewReader(rr.replay.Bytes()))
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("second read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("third read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("close rr", func(t *testing.T) {
			err := rr.Close()
			require.NoError(t, err)
			assert.Nil(t, rr.data)
			assert.Nil(t, rr.replay)
		})
	})

	t.Run("read in full, then partial read", func(t *testing.T) {
		rr := newReplayable()
		defer rr.Close()

		t.Run("first read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		// Read minByteSliceCapacity + 100
		// This is more than the default size of the replay buffer
		partial := minByteSliceCapacity + 100

		r := rr.RawData()
		t.Run("second, partial read", func(t *testing.T) {
			buf := make([]byte, partial)
			n, err := io.ReadFull(r, buf)
			require.NoError(t, err)
			assert.Equal(t, partial, n)
			assert.Equal(t, message[:partial], buf)
		})

		t.Run("read rest", func(t *testing.T) {
			read, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Len(t, read, len(message)-partial)
			// Continue from byte "partial"
			assert.Equal(t, message[partial:], read)
		})

		t.Run("second read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("close rr", func(t *testing.T) {
			err := rr.Close()
			require.NoError(t, err)
			assert.Nil(t, rr.data)
			assert.Nil(t, rr.replay)
		})
	})

	t.Run("partial read, then read in full", func(t *testing.T) {
		rr := newReplayable()
		defer rr.Close()

		// Read minByteSliceCapacity + 100
		// This is more than the default size of the replay buffer
		partial := minByteSliceCapacity + 100

		t.Run("first, partial read", func(t *testing.T) {
			buf := make([]byte, partial)
			n, err := io.ReadFull(rr.RawData(), buf)

			require.NoError(t, err)
			assert.Equal(t, partial, n)
			assert.Equal(t, message[:partial], buf)
		})

		t.Run("replay buffer has partial data", func(t *testing.T) {
			assert.Equal(t, partial, rr.replay.Len())
			read, err := io.ReadAll(bytes.NewReader(rr.replay.Bytes()))
			require.NoError(t, err)
			assert.Equal(t, message[:partial], read)
		})

		t.Run("second read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("rr.data is EOF", func(t *testing.T) {
			buf := make([]byte, partial)
			n, err := io.ReadFull(rr.data, buf)
			assert.Equal(t, 0, n)
			assert.Truef(t, errors.Is(err, io.EOF) || errors.Is(err, http.ErrBodyReadAfterClose), "unexpected error: %v", err)
		})

		t.Run("replay buffer is full", func(t *testing.T) {
			assert.Len(t, message, rr.replay.Len())
			read, err := io.ReadAll(bytes.NewReader(rr.replay.Bytes()))
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("third read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		t.Run("close rr", func(t *testing.T) {
			err := rr.Close()
			require.NoError(t, err)
			assert.Nil(t, rr.data)
			assert.Nil(t, rr.replay)
		})
	})

	// A resiliency attempt that timed out keeps running and can call RawData() after the next attempt has read the body,
	// then return without reading because its context is canceled.
	t.Run("read in full, then RawData not read", func(t *testing.T) {
		rr := newReplayable()
		defer rr.Close()

		t.Run("first read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})

		_ = rr.RawData()

		t.Run("third read in full", func(t *testing.T) {
			read, err := io.ReadAll(rr.RawData())
			require.NoError(t, err)
			assert.Equal(t, message, read)
		})
	})
}

// net/http's HTTP/2 transport closes a request body in its own goroutine,
// which can run while another goroutine is still reading that body.
func TestReplayableRequestConcurrentReadClose(t *testing.T) {
	for range 100 {
		rr := &replayableRequest{}
		rr.WithRawData(http.NoBody)
		rr.SetReplay(true)

		body, ok := rr.RawData().(io.ReadCloser)
		require.True(t, ok)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			assert.NotPanics(t, func() { _, _ = io.ReadAll(body) })
		})
		wg.Go(func() {
			<-start
			assert.NotPanics(t, func() { _ = body.Close() })
		})
		close(start)
		wg.Wait()

		require.NoError(t, rr.Close())
		if t.Failed() {
			return
		}
	}
}

// net/http can still read a request body after the invocation is over and
// the request is closed. Close puts the replay buffer back in the pool, so
// such a reader must neither read from it nor write into it any more.
func TestReplayableRequestReadAfterClose(t *testing.T) {
	rr := &replayableRequest{}
	// Not an io.Closer, so Close cannot stop the tee from reading more of it.
	rr.WithRawData(strings.NewReader("hello world"))
	rr.SetReplay(true)

	// A first attempt reads "hello" into the replay buffer.
	_, err := io.ReadFull(rr.RawData(), make([]byte, 5))
	require.NoError(t, err)

	// The reader of a retry is still in use when the request is closed.
	body := rr.RawData()
	replay := rr.replay
	require.NoError(t, rr.Close())

	// Another request takes the buffer from the pool and writes its body.
	replay.Reset()
	replay.WriteString("OTHER")

	read, err := io.ReadAll(body)
	assert.Equal(t, "hello", string(read), "the reader read another request's bytes")
	assert.Equal(t, "OTHER", replay.String(), "the reader wrote into another request's buffer")
	assert.ErrorIs(t, err, io.ErrClosedPipe)
}

// readerCloser is a io.Reader that can be closed. Once the stream is closed, reading from it returns an error.
type readerCloser struct {
	r      io.Reader
	closed bool
}

func newReaderCloser(r io.Reader) *readerCloser {
	return &readerCloser{
		r:      r,
		closed: false,
	}
}

func (b *readerCloser) Read(p []byte) (n int, err error) {
	if b.closed {
		// Use http.ErrBodyReadAfterClose which is the error returned by http.Response.Body
		return 0, http.ErrBodyReadAfterClose
	}
	return b.r.Read(p)
}

func (b *readerCloser) Close() error {
	b.closed = true
	return nil
}
