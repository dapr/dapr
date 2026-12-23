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
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/baggage"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	compapi "github.com/dapr/dapr/pkg/apis/components/v1alpha1"
	"github.com/dapr/dapr/pkg/apphealth"
	"github.com/dapr/dapr/pkg/config"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	httpMiddleware "github.com/dapr/dapr/pkg/middleware/http"
	"github.com/dapr/dapr/pkg/responsewriter"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	"github.com/dapr/dapr/utils"
)

// testConcurrencyHandler is used for testing max concurrency.
type testConcurrencyHandler struct {
	maxCalls     int32
	currentCalls *atomic.Int32
	testFailed   bool
}

func (t *testConcurrencyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cur := t.currentCalls.Add(1)

	if cur > t.maxCalls {
		t.testFailed = true
	}

	t.currentCalls.Add(-1)
	io.WriteString(w, r.URL.RawQuery)
}

type testContentTypeHandler struct{}

func (t *testContentTypeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.WriteString(w, r.Header.Get("Content-Type"))
}

type testHandlerHeaders struct{}

func (t *testHandlerHeaders) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	headers := map[string]string{}
	for k, v := range r.Header {
		headers[k] = v[0]
	}
	json.NewEncoder(w).Encode(headers)
}

// testQueryStringHandler is used for querystring test.
type testQueryStringHandler struct {
	serverURL string

	t *testing.T
}

func (th *testQueryStringHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	assert.Equal(th.t, th.serverURL, r.Host)
	io.WriteString(w, r.URL.RawQuery)
}

// testStatusCodeHandler is used to send responses with a given status code.
type testStatusCodeHandler struct {
	Code int
}

func (t *testStatusCodeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	code, err := strconv.Atoi(r.Header.Get("x-response-status"))
	if err != nil || code == 0 {
		code = t.Code
		if code == 0 {
			code = 200
		}
	}
	w.WriteHeader(code)
	w.Write([]byte(strconv.Itoa(code)))
}

// testBodyEchoHandler sends back the body it receives
type testBodyEchoHandler struct{}

func (t *testBodyEchoHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("content-type", r.Header.Get("content-type"))
	w.WriteHeader(http.StatusOK)
	io.Copy(w, r.Body)
}

// testHeadersHandler sends back the headers it receives
type testHeadersHandler struct{}

func (t *testHeadersHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("content-type", invokev1.JSONContentType)
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(r.Header)
}

// testUppercaseHandler responds with "true" if the body contains all-uppercase ASCII characters, or "false" otherwise
type testUppercaseHandler struct{}

func (t *testUppercaseHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("content-type", "text/plain")

	b, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	for i := range b {
		if b[i] < 'A' || b[i] > 'Z' {
			w.Write([]byte("false"))
			return
		}
	}

	w.Write([]byte("true"))
}

func TestInvokeMethodMiddlewaresPipeline(t *testing.T) {
	var th http.Handler = &testStatusCodeHandler{Code: http.StatusOK}
	server := httptest.NewServer(th)
	ctx := t.Context()

	t.Run("pipeline should be called when handlers are not empty", func(t *testing.T) {
		called := 0
		middleware := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called++
				next.ServeHTTP(w, r)
			})
		}
		pipeline := httpMiddleware.New()
		pipeline.Add(httpMiddleware.Spec{
			Component: compapi.Component{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec:       compapi.ComponentSpec{Type: "middleware.http.test", Version: "v1"},
			},
			Implementation: middleware,
		})
		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware: pipeline.BuildPipelineFromSpec("test", &config.PipelineSpec{
				Handlers: []config.HandlerSpec{
					{Name: "test", Type: "middleware.http.test", Version: "v1"},
				},
			}),
		}
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "param1=val1&param2=val2")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		assert.Equal(t, 1, called)
		assert.Equal(t, int32(http.StatusOK), resp.Status().GetCode())
	})

	t.Run("request can be short-circuited by middleware pipeline", func(t *testing.T) {
		called := 0
		middleware := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called++
				w.WriteHeader(http.StatusBadGateway)
			})
		}

		pipeline := httpMiddleware.New()
		pipeline.Add(httpMiddleware.Spec{
			Component: compapi.Component{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec:       compapi.ComponentSpec{Type: "middleware.http.test", Version: "v1"},
			},
			Implementation: middleware,
		})
		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware: pipeline.BuildPipelineFromSpec("test", &config.PipelineSpec{
				Handlers: []config.HandlerSpec{
					{Name: "test", Type: "middleware.http.test", Version: "v1"},
				},
			}),
		}
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "param1=val1&param2=val2")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		assert.Equal(t, 1, called)
		assert.Equal(t, int32(http.StatusBadGateway), resp.Status().GetCode())
	})

	server.Close()

	t.Run("test uppercase middleware", func(t *testing.T) {
		server = httptest.NewServer(&testBodyEchoHandler{})
		defer server.Close()

		pipeline := httpMiddleware.New()
		pipeline.Add(httpMiddleware.Spec{
			Component: compapi.Component{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec:       compapi.ComponentSpec{Type: "middleware.http.test", Version: "v1"},
			},
			Implementation: utils.UppercaseRequestMiddleware,
		})

		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware: pipeline.BuildPipelineFromSpec("test", &config.PipelineSpec{
				Handlers: []config.HandlerSpec{
					{Name: "test", Type: "middleware.http.test", Version: "v1"},
				},
			}),
		}
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "param1=val1&param2=val2").
			WithRawDataString("m'illumino d'immenso").
			WithContentType("text/plain")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()
		require.Equal(t, int32(http.StatusOK), resp.Status().GetCode())
		assert.Equal(t, "text/plain", resp.ContentType())
		assert.Equal(t, "M'ILLUMINO D'IMMENSO", string(body))
	})

	t.Run("test uppercase middleware on request only", func(t *testing.T) {
		server = httptest.NewServer(&testUppercaseHandler{})
		defer server.Close()

		pipeline := httpMiddleware.New()
		pipeline.Add(httpMiddleware.Spec{
			Component: compapi.Component{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec:       compapi.ComponentSpec{Type: "middleware.http.test", Version: "v1"},
			},
			Implementation: utils.UppercaseRequestMiddleware,
		})

		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware: pipeline.BuildPipelineFromSpec("test", &config.PipelineSpec{
				Handlers: []config.HandlerSpec{
					{Name: "test", Type: "middleware.http.test", Version: "v1"},
				},
			}),
		}
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "param1=val1&param2=val2").
			WithRawDataString("helloworld").
			WithContentType("text/plain")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()
		require.Equal(t, int32(http.StatusOK), resp.Status().GetCode())
		assert.Equal(t, "text/plain", resp.ContentType())
		assert.Equal(t, "true", string(body))
	})

	t.Run("test uppercase middleware on response only", func(t *testing.T) {
		server = httptest.NewServer(&testUppercaseHandler{})
		defer server.Close()

		pipeline := httpMiddleware.New()
		pipeline.Add(httpMiddleware.Spec{
			Component: compapi.Component{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
				Spec:       compapi.ComponentSpec{Type: "middleware.http.test", Version: "v1"},
			},
			Implementation: utils.UppercaseResponseMiddleware,
		})

		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware: pipeline.BuildPipelineFromSpec("test", &config.PipelineSpec{
				Handlers: []config.HandlerSpec{
					{Name: "test", Type: "middleware.http.test", Version: "v1"},
				},
			}),
		}
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "param1=val1&param2=val2").
			WithRawDataString("helloworld").
			WithContentType("text/plain")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()
		require.Equal(t, int32(http.StatusOK), resp.Status().GetCode())
		assert.Equal(t, "text/plain", resp.ContentType())
		assert.Equal(t, "FALSE", string(body))
	})

	t.Run("test uppercase middleware on both request and response", func(t *testing.T) {
		server = httptest.NewServer(&testUppercaseHandler{})
		defer server.Close()

		pipeline := httpMiddleware.New()
		pipeline.Add(httpMiddleware.Spec{
			Component: compapi.Component{
				ObjectMeta: metav1.ObjectMeta{Name: "test1"},
				Spec:       compapi.ComponentSpec{Type: "middleware.http.test1", Version: "v1"},
			},
			Implementation: utils.UppercaseRequestMiddleware,
		})
		pipeline.Add(httpMiddleware.Spec{
			Component: compapi.Component{
				ObjectMeta: metav1.ObjectMeta{Name: "test2"},
				Spec:       compapi.ComponentSpec{Type: "middleware.http.test2", Version: "v1"},
			},
			Implementation: utils.UppercaseResponseMiddleware,
		})

		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware: pipeline.BuildPipelineFromSpec("test", &config.PipelineSpec{
				Handlers: []config.HandlerSpec{
					{Name: "test1", Type: "middleware.http.test1", Version: "v1"},
					{Name: "test2", Type: "middleware.http.test2", Version: "v1"},
				},
			}),
		}
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "param1=val1&param2=val2").
			WithRawDataString("helloworld").
			WithContentType("text/plain")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()
		require.Equal(t, int32(http.StatusOK), resp.Status().GetCode())
		assert.Equal(t, "text/plain", resp.ContentType())
		assert.Equal(t, "TRUE", string(body))
	})
}

func TestInvokeMethodHeaders(t *testing.T) {
	th := &testHeadersHandler{}
	ctx := t.Context()
	server := httptest.NewServer(th)
	defer server.Close()

	t.Run("content-type is included", func(t *testing.T) {
		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			tracingSpec: &config.TracingSpec{
				SamplingRate: "0",
			},
			middleware: httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "").
			WithContentType("test/dapr")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()

		headers := map[string][]string{}
		err = json.NewDecoder(resp.RawData()).Decode(&headers)
		require.NoError(t, err)
		require.Len(t, headers["Content-Type"], 1)
		assert.Equal(t, "test/dapr", headers["Content-Type"][0])
	})

	t.Run("content-type is omitted when empty", func(t *testing.T) {
		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			tracingSpec: &config.TracingSpec{
				SamplingRate: "0",
			},
			middleware: httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "").
			WithContentType("")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()

		headers := map[string][]string{}
		err = json.NewDecoder(resp.RawData()).Decode(&headers)
		require.NoError(t, err)
		require.Empty(t, headers["Content-Type"])
	})
}

func TestInvokeMethod(t *testing.T) {
	th := &testQueryStringHandler{t: t, serverURL: ""}
	ctx := t.Context()
	server := httptest.NewServer(th)
	defer server.Close()

	t.Run("query string", func(t *testing.T) {
		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			tracingSpec: &config.TracingSpec{
				SamplingRate: "0",
			},
			middleware: httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}
		th.serverURL = server.URL[len("http://"):]
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "param1=val1&param2=val2")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()
		assert.Equal(t, "param1=val1&param2=val2", string(body))
	})

	t.Run("tracing is enabled", func(t *testing.T) {
		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			tracingSpec: &config.TracingSpec{
				SamplingRate: "1",
			},
			middleware: httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}
		th.serverURL = server.URL[len("http://"):]
		fakeReq := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "")
		defer fakeReq.Close()

		// act
		resp, err := c.InvokeMethod(ctx, fakeReq, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()
		assert.Empty(t, string(body))
	})
}

func TestInvokeMethodMaxConcurrency(t *testing.T) {
	ctx := t.Context()
	t.Run("single concurrency", func(t *testing.T) {
		handler := testConcurrencyHandler{
			maxCalls:     1,
			currentCalls: &atomic.Int32{},
		}
		server := httptest.NewServer(&handler)
		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			ch:          make(chan struct{}, 1),
			middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}

		// act
		var wg sync.WaitGroup
		wg.Add(5)
		for range 5 {
			go func() {
				req := invokev1.
					NewInvokeMethodRequest("method").
					WithHTTPExtension("GET", "")
				defer req.Close()
				resp, err := c.InvokeMethod(ctx, req, "")
				assert.NoError(t, err)
				defer resp.Close()
				wg.Done()
			}()
		}
		wg.Wait()

		// assert
		assert.False(t, handler.testFailed)
		server.Close()
	})

	t.Run("10 concurrent calls", func(t *testing.T) {
		handler := testConcurrencyHandler{
			maxCalls:     10,
			currentCalls: &atomic.Int32{},
		}
		server := httptest.NewServer(&handler)
		c := Channel{
			baseAddress: server.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			ch:          make(chan struct{}, 1),
			middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}

		// act
		var wg sync.WaitGroup
		wg.Add(20)
		for range 20 {
			go func() {
				req := invokev1.
					NewInvokeMethodRequest("method").
					WithHTTPExtension("GET", "")
				defer req.Close()
				resp, err := c.InvokeMethod(ctx, req, "")
				assert.NoError(t, err)
				defer resp.Close()
				wg.Done()
			}()
		}
		wg.Wait()

		// assert
		assert.False(t, handler.testFailed)
		server.Close()
	})

	t.Run("introduce failures", func(t *testing.T) {
		handler := testConcurrencyHandler{
			maxCalls:     5,
			currentCalls: &atomic.Int32{},
		}
		server := httptest.NewServer(&handler)
		c := Channel{
			// False address to make first calls fail
			baseAddress: "http://0.0.0.0:0",
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			ch:          make(chan struct{}, 1),
			middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}

		// act
		for i := range 20 {
			if i == 10 {
				c.baseAddress = server.URL
			}
			req := invokev1.
				NewInvokeMethodRequest("method").
				WithHTTPExtension("GET", "")
			defer req.Close()
			resp, err := c.InvokeMethod(ctx, req, "")
			if resp != nil {
				defer resp.Close()
			}
			if i < 10 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		}

		// assert
		assert.False(t, handler.testFailed)
		server.Close()
	})
}

func TestInvokeWithHeaders(t *testing.T) {
	ctx := t.Context()
	testServer := httptest.NewServer(&testHandlerHeaders{})
	c := Channel{
		baseAddress: testServer.URL,
		client:      http.DefaultClient,
		compStore:   compstore.New(),
		middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
	}

	req := invokev1.NewInvokeMethodRequest("method").
		WithMetadata(map[string][]string{
			"H1": {"v1"},
			"H2": {"v2"},
		}).
		WithHTTPExtension(http.MethodPost, "")
	defer req.Close()

	// act
	resp, err := c.InvokeMethod(ctx, req, "")

	// assert
	require.NoError(t, err)
	defer resp.Close()
	body, _ := resp.RawDataFull()

	actual := map[string]string{}
	json.Unmarshal(body, &actual)

	require.NoError(t, err)
	assert.Contains(t, "v1", actual["H1"])
	assert.Contains(t, "v2", actual["H2"])
	testServer.Close()
}

func TestContentType(t *testing.T) {
	ctx := t.Context()

	t.Run("no default content type", func(t *testing.T) {
		handler := &testContentTypeHandler{}
		testServer := httptest.NewServer(handler)
		c := Channel{
			baseAddress: testServer.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}
		req := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodGet, "")
		defer req.Close()

		// act
		resp, err := c.InvokeMethod(ctx, req, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()
		assert.Empty(t, resp.ContentType())
		assert.Equal(t, []byte{}, body)
		testServer.Close()
	})

	t.Run("application/json", func(t *testing.T) {
		handler := &testContentTypeHandler{}
		testServer := httptest.NewServer(handler)
		c := Channel{
			baseAddress: testServer.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}
		req := invokev1.NewInvokeMethodRequest("method").
			WithContentType("application/json").
			WithHTTPExtension(http.MethodPost, "")
		defer req.Close()

		// act
		resp, err := c.InvokeMethod(ctx, req, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()
		assert.Equal(t, "text/plain; charset=utf-8", resp.ContentType())
		assert.Equal(t, []byte("application/json"), body)
		testServer.Close()
	})

	t.Run("text/plain", func(t *testing.T) {
		handler := &testContentTypeHandler{}
		testServer := httptest.NewServer(handler)
		c := Channel{
			baseAddress: testServer.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}
		req := invokev1.NewInvokeMethodRequest("method").
			WithContentType("text/plain").
			WithHTTPExtension(http.MethodPost, "")
		defer req.Close()

		// act
		resp, err := c.InvokeMethod(ctx, req, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()
		assert.Equal(t, "text/plain; charset=utf-8", resp.ContentType())
		assert.Equal(t, []byte("text/plain"), body)
		testServer.Close()
	})
}

func TestContentLength(t *testing.T) {
	ctx := t.Context()

	handler := &testHandlerHeaders{}
	testServer := httptest.NewServer(handler)
	c := Channel{
		baseAddress: testServer.URL,
		client:      http.DefaultClient,
		compStore:   compstore.New(),
		middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
	}
	req := invokev1.NewInvokeMethodRequest("method").
		WithContentType("text/plain").
		WithMetadata(map[string][]string{invokev1.ContentLengthHeader: {"1"}}).
		WithHTTPExtension(http.MethodPost, "").
		WithRawDataString("1")
	defer req.Close()

	// act
	resp, err := c.InvokeMethod(ctx, req, "")

	// assert
	require.NoError(t, err)
	defer resp.Close()
	body, _ := resp.RawDataFull()
	actual := map[string]string{}
	json.Unmarshal(body, &actual)
	_, hasContentLength := actual["Content-Length"]
	require.NoError(t, err)
	assert.True(t, hasContentLength)
	testServer.Close()
}

func TestInvokeMethodSSE(t *testing.T) {
	ctx := t.Context()

	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("data: hello\n\n"))
	}))
	t.Cleanup(testServer.Close)
	c := Channel{
		baseAddress: testServer.URL,
		client:      http.DefaultClient,
		compStore:   compstore.New(),
		middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
	}

	t.Run("response writer attached streams to the caller and returns no response", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := invokev1.NewInvokeMethodRequest("method").
			WithMetadata(map[string][]string{"Accept": {"text/event-stream"}}).
			WithHTTPExtension(http.MethodGet, "").
			WithHTTPResponseWriter(rec)
		defer req.Close()

		resp, err := c.InvokeMethod(ctx, req, "")
		require.NoError(t, err)
		assert.Nil(t, resp)
		assert.Equal(t, "data: hello\n\n", rec.Body.String())
	})

	t.Run("no response writer returns a regular response", func(t *testing.T) {
		req := invokev1.NewInvokeMethodRequest("method").
			WithMetadata(map[string][]string{"Accept": {"text/event-stream"}}).
			WithHTTPExtension(http.MethodGet, "")
		defer req.Close()

		resp, err := c.InvokeMethod(ctx, req, "")
		require.NoError(t, err)
		require.NotNil(t, resp)
		defer resp.Close()
		assert.Equal(t, int32(http.StatusOK), resp.Status().GetCode())
		body, err := resp.RawDataFull()
		require.NoError(t, err)
		assert.Equal(t, "data: hello\n\n", string(body))
	})
}

// flushRecorder records what a ResponseRecorder held when it was first
// flushed.
type flushRecorder struct {
	*httptest.ResponseRecorder
	flushed     chan struct{}
	once        sync.Once
	code        int
	header      http.Header
	bodyWritten int
}

// attemptsWriter stands in for the HTTP API's writer for service
// invocation, which gives each attempt a writer of its own.
type attemptsWriter struct {
	http.ResponseWriter
	ctx     context.Context
	attempt *flushRecorder
}

func (a *attemptsWriter) ForAttempt(ctx context.Context) http.ResponseWriter {
	a.ctx = ctx
	return a.attempt
}

func newFlushRecorder() *flushRecorder {
	return &flushRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		flushed:          make(chan struct{}),
	}
}

func (f *flushRecorder) Flush() {
	f.once.Do(func() {
		f.code = f.Code
		f.header = f.Header().Clone()
		f.bodyWritten = f.Body.Len()
		close(f.flushed)
	})
	f.ResponseRecorder.Flush()
}

func TestInvokeMethodSSEHeadersBeforeBody(t *testing.T) {
	ctx := t.Context()

	newChannel := func(t *testing.T, handler http.HandlerFunc) *Channel {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		return &Channel{
			baseAddress: srv.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}
	}

	newRequest := func(t *testing.T, w http.ResponseWriter) *invokev1.InvokeMethodRequest {
		req := invokev1.NewInvokeMethodRequest("method").
			WithMetadata(map[string][]string{"Accept": {"text/event-stream"}}).
			WithHTTPExtension(http.MethodGet, "").
			WithHTTPResponseWriter(w)
		t.Cleanup(func() { req.Close() })
		return req
	}

	t.Run("an event stream goes to the writer of its attempt", func(t *testing.T) {
		c := newChannel(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("data: hello\n\n"))
		})

		shared := httptest.NewRecorder()
		aw := &attemptsWriter{ResponseWriter: shared, attempt: newFlushRecorder()}
		attemptCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		_, err := c.InvokeMethod(attemptCtx, newRequest(t, aw), "")
		require.NoError(t, err)
		assert.Equal(t, "data: hello\n\n", aw.attempt.Body.String())
		assert.Zero(t, shared.Body.Len())
		// The attempt's writer is bound to the context of the attempt.
		require.NotNil(t, aw.ctx)
		cancel()
		require.Error(t, aw.ctx.Err())
	})

	t.Run("the status and headers are flushed before the first event", func(t *testing.T) {
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseApp := func() { releaseOnce.Do(func() { close(release) }) }

		c := newChannel(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusCreated)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Write([]byte("data: hello\n\n"))
		})
		// Registered after the server, so that it runs before the server
		// waits for the app's handler to return.
		t.Cleanup(releaseApp)

		rec := newFlushRecorder()
		// The hook stands in for the tracing middleware, which adds
		// traceparent when the status is written.
		rw := responsewriter.NewResponseWriter(rec)
		rw.Before(func(rw responsewriter.ResponseWriter) {
			rw.Header().Set("Traceparent", "set-by-hook")
		})
		req := newRequest(t, rw)

		type result struct {
			resp *invokev1.InvokeMethodResponse
			err  error
		}
		resCh := make(chan result, 1)
		go func() {
			resp, err := c.InvokeMethod(ctx, req, "")
			resCh <- result{resp, err}
		}()

		select {
		case <-rec.flushed:
		case <-time.After(5 * time.Second):
			require.Fail(t, "the status and headers were not flushed while the app held its first event")
		}
		assert.Equal(t, http.StatusCreated, rec.code)
		assert.Equal(t, "text/event-stream", rec.header.Get("Content-Type"))
		assert.Equal(t, "set-by-hook", rec.header.Get("Traceparent"))
		assert.Zero(t, rec.bodyWritten)

		releaseApp()
		res := <-resCh
		require.NoError(t, res.err)
		assert.Nil(t, res.resp)
		assert.Equal(t, "data: hello\n\n", rec.Body.String())
	})

	t.Run("without a Content-Type the status is not written before the first event", func(t *testing.T) {
		c := newChannel(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			// The app fails before its first event.
			panic(http.ErrAbortHandler)
		})

		rw := responsewriter.NewResponseWriter(newFlushRecorder())
		_, err := c.InvokeMethod(ctx, newRequest(t, rw), "")
		require.Error(t, err)
		// The status is still free for a retry or an error response.
		assert.False(t, rw.Written())
	})

	t.Run("without a Content-Type the headers wait for the first event", func(t *testing.T) {
		c := newChannel(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			w.Write([]byte("data: hello\n\n"))
		})

		rec := newFlushRecorder()
		resp, err := c.InvokeMethod(ctx, newRequest(t, rec), "")
		require.NoError(t, err)
		assert.Nil(t, resp)

		// The first flush came with the body, so that net/http can work out
		// the Content-Type from it.
		select {
		case <-rec.flushed:
		default:
			require.Fail(t, "the response was never flushed")
		}
		assert.Equal(t, len("data: hello\n\n"), rec.bodyWritten)
	})
}

func TestInvokeMethodUnknownLength(t *testing.T) {
	ctx := t.Context()

	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		unknown bool
	}{
		"a body written before the handler returns has its length set": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte("hello"))
			},
			unknown: false,
		},
		"an empty body has its length set": {
			handler: func(w http.ResponseWriter, r *http.Request) {},
			unknown: false,
		},
		"a body sent after the headers were flushed has no length": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				w.Write([]byte("hello"))
			},
			unknown: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			t.Cleanup(srv.Close)
			c := Channel{
				baseAddress: srv.URL,
				client:      http.DefaultClient,
				compStore:   compstore.New(),
				middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
			}

			req := invokev1.NewInvokeMethodRequest("method").
				WithHTTPExtension(http.MethodGet, "")
			defer req.Close()

			resp, err := c.InvokeMethod(ctx, req, "")
			require.NoError(t, err)
			defer resp.Close()
			assert.Equal(t, tc.unknown, resp.HasUnknownLength())
			_, err = resp.RawDataFull()
			require.NoError(t, err)
		})
	}
}

func TestAppToken(t *testing.T) {
	t.Run("token present", func(t *testing.T) {
		ctx := t.Context()
		testServer := httptest.NewServer(&testHandlerHeaders{})
		c := Channel{
			baseAddress:    testServer.URL,
			client:         http.DefaultClient,
			appHeaderToken: "token1",
			compStore:      compstore.New(),
			middleware:     httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}

		req := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "")
		defer req.Close()

		// act
		resp, err := c.InvokeMethod(ctx, req, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()

		actual := map[string]string{}
		json.Unmarshal(body, &actual)

		_, hasToken := actual["Dapr-Api-Token"]
		require.NoError(t, err)
		assert.True(t, hasToken)
		testServer.Close()
	})

	t.Run("token not present", func(t *testing.T) {
		ctx := t.Context()
		testServer := httptest.NewServer(&testHandlerHeaders{})
		c := Channel{
			baseAddress: testServer.URL,
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
		}

		req := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodPost, "")
		defer req.Close()

		// act
		resp, err := c.InvokeMethod(ctx, req, "")

		// assert
		require.NoError(t, err)
		defer resp.Close()
		body, _ := resp.RawDataFull()

		actual := map[string]string{}
		json.Unmarshal(body, &actual)

		_, hasToken := actual["Dapr-Api-Token"]
		require.NoError(t, err)
		assert.False(t, hasToken)
		testServer.Close()
	})
}

func TestHealthProbe(t *testing.T) {
	ctx := t.Context()
	h := &testStatusCodeHandler{}
	testServer := httptest.NewServer(h)
	c := Channel{
		baseAddress: testServer.URL,
		client:      http.DefaultClient,
		compStore:   compstore.New(),
		middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
	}

	var (
		status *apphealth.Status
		err    error
	)

	// OK response
	status, err = c.HealthProbe(ctx)
	require.NoError(t, err)
	assert.True(t, status.IsHealthy)

	// Non-2xx status code
	h.Code = 500
	status, err = c.HealthProbe(ctx)
	require.NoError(t, err)
	assert.False(t, status.IsHealthy)

	// Stopped server
	// Should still return no error, but a failed probe
	testServer.Close()
	status, err = c.HealthProbe(ctx)
	require.NoError(t, err)
	assert.False(t, status.IsHealthy)
}

func TestNoInvalidTraceContext(t *testing.T) {
	ctx := t.Context()

	handler := &testHandlerHeaders{}
	testServer := httptest.NewServer(handler)
	c := Channel{
		baseAddress: testServer.URL,
		client:      http.DefaultClient,
		compStore:   compstore.New(),
		middleware:  httpMiddleware.New().BuildPipelineFromSpec("test", nil),
	}
	req := invokev1.NewInvokeMethodRequest("method").
		WithContentType("text/plain").
		WithMetadata(map[string][]string{invokev1.ContentLengthHeader: {"1"}}).
		WithHTTPExtension(http.MethodPost, "").
		WithRawDataString("1")
	defer req.Close()

	// act
	resp, err := c.InvokeMethod(ctx, req, "")

	// assert
	require.NoError(t, err)
	defer resp.Close()
	body, _ := resp.RawDataFull()
	actual := map[string]string{}
	json.Unmarshal(body, &actual)
	traceparent, hasTraceparent := actual["Traceparent"]
	require.NoError(t, err)
	if hasTraceparent {
		assert.NotEqual(t, "00-00000000000000000000000000000000-0000000000000000-00", traceparent)
	}
	testServer.Close()
}

func TestConstructRequestInjectsBaggage(t *testing.T) {
	bag, err := baggage.Parse("key=value")
	require.NoError(t, err)

	ctx := baggage.ContextWithBaggage(t.Context(), bag)

	c := Channel{baseAddress: "http://localhost", compStore: compstore.New()}
	req := invokev1.NewInvokeMethodRequest("method").WithHTTPExtension(http.MethodPost, "")
	defer req.Close()

	channelReq, err := c.constructRequest(ctx, req, "")
	require.NoError(t, err)
	assert.Equal(t, "key=value", channelReq.Header.Get("baggage"))
}

func TestConcurrencyLimiterContext(t *testing.T) {
	t.Run("invokeMethodV1 acquire respects context cancellation", func(t *testing.T) {
		c := Channel{
			baseAddress: "http://localhost:0",
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			ch:          make(chan struct{}, 1),
		}
		c.ch <- struct{}{}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		req := invokev1.NewInvokeMethodRequest("method").
			WithHTTPExtension(http.MethodGet, "")
		defer req.Close()

		errCh := make(chan error, 1)
		go func() {
			_, err := c.InvokeMethod(ctx, req, "")
			errCh <- err
		}()

		select {
		case err := <-errCh:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second * 5):
			t.Fatal("InvokeMethod did not return after context cancellation while the limiter was full")
		}
	})

	t.Run("sendJob acquire respects context cancellation", func(t *testing.T) {
		c := Channel{
			baseAddress: "http://localhost:0",
			client:      http.DefaultClient,
			compStore:   compstore.New(),
			ch:          make(chan struct{}, 1),
		}
		c.ch <- struct{}{}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		errCh := make(chan error, 1)
		go func() {
			_, err := c.TriggerJob(ctx, "job", nil)
			errCh <- err
		}()

		select {
		case err := <-errCh:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second * 5):
			t.Fatal("TriggerJob did not return after context cancellation while the limiter was full")
		}
	})
}
