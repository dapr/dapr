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
	"encoding/base64"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	epb "google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

func TestInternalMetadataToHTTPHeader(t *testing.T) {
	testValue := &internalv1pb.ListStringValue{
		Values: []string{"fakeValue"},
	}

	fakeMetadata := map[string]*internalv1pb.ListStringValue{
		"custom-header":  testValue,
		":method":        testValue,
		":scheme":        testValue,
		":path":          testValue,
		":authority":     testValue,
		"grpc-timeout":   testValue,
		"content-type":   testValue, // skip
		"content-length": testValue, // skip
		"grpc-trace-bin": testValue,
	}

	expectedKeyNames := []string{"custom-header", "dapr-method", "dapr-scheme", "dapr-path", "dapr-authority", "dapr-grpc-timeout"}
	savedHeaderKeyNames := []string{}
	ctx := t.Context()
	InternalMetadataToHTTPHeader(ctx, fakeMetadata, func(k, v string) {
		savedHeaderKeyNames = append(savedHeaderKeyNames, k)
	})

	sort.Strings(expectedKeyNames)
	sort.Strings(savedHeaderKeyNames)

	assert.Equal(t, expectedKeyNames, savedHeaderKeyNames)

	t.Run("preserves multiple baggage headers", func(t *testing.T) {
		baggageMetadata := map[string]*internalv1pb.ListStringValue{
			"baggage": {
				Values: []string{"userId=alice", "serverNode=DF"},
			},
		}
		var receivedBaggage []string
		InternalMetadataToHTTPHeader(ctx, baggageMetadata, func(k, v string) {
			if k == "baggage" {
				receivedBaggage = append(receivedBaggage, v)
			}
		})
		assert.Equal(t, []string{"userId=alice", "serverNode=DF"}, receivedBaggage)
	})
}

func TestIsPermanentHTTPHeader(t *testing.T) {
	permanentHeaders := []string{
		"Accept", "accept", "ACCEPT",
		"Content-Type", "content-type", "CoNtEnT-TyPe",
		"Connection", "connection",
		"Host", "host", "HOST",
		"Cookie", "cookie",
		"Date", "date",
		"Transfer-Encoding", "transfer-encoding",
		"Upgrade", "upgrade",
		"Keep-Alive", "keep-alive",
		"Proxy-Connection", "proxy-connection",
		"Origin", "origin",
		"Pragma", "pragma",
		"Referer", "referer",
		"Warning", "warning",
		"If-Match", "if-match",
	}
	for _, h := range permanentHeaders {
		assert.True(t, isPermanentHTTPHeader(h), "expected %q to be permanent HTTP header", h)
	}

	nonPermanentHeaders := []string{
		"X-Custom-Header", "custom-header", "Authorization", "my-header",
	}
	for _, h := range nonPermanentHeaders {
		assert.False(t, isPermanentHTTPHeader(h), "expected %q to NOT be permanent HTTP header", h)
	}
}

func TestIsHopByHopHeader(t *testing.T) {
	hopByHopHeaders := []string{
		"Connection", "connection",
		"Keep-Alive", "keep-alive",
		"Proxy-Connection", "proxy-connection",
		"Transfer-Encoding", "transfer-encoding",
		"Upgrade", "upgrade",
		"HTTP2-Settings", "http2-settings",
		"TE", "te",
		"Trailer", "trailer",
		"Proxy-Authorization", "proxy-authorization",
		"Proxy-Authenticate", "proxy-authenticate",
	}
	for _, h := range hopByHopHeaders {
		assert.True(t, IsHopByHopHeader(h), "expected %q to be hop-by-hop", h)
	}

	endToEndHeaders := []string{
		"Content-Type", "Accept", "Authorization", "X-Custom-Header",
	}
	for _, h := range endToEndHeaders {
		assert.False(t, IsHopByHopHeader(h), "expected %q to NOT be hop-by-hop", h)
	}
}

func TestInternalMetadataToHTTPHeaderStripsHopByHop(t *testing.T) {
	testValue := &internalv1pb.ListStringValue{
		Values: []string{"fakeValue"},
	}

	fakeMetadata := map[string]*internalv1pb.ListStringValue{
		"custom-header":  testValue,
		"Connection":     testValue,
		"Upgrade":        testValue,
		"HTTP2-Settings": testValue,
		"Keep-Alive":     testValue,
		"TE":             testValue,
	}

	savedHeaderKeyNames := []string{}
	ctx := t.Context()
	InternalMetadataToHTTPHeader(ctx, fakeMetadata, func(k, v string) {
		savedHeaderKeyNames = append(savedHeaderKeyNames, k)
	})

	assert.Equal(t, []string{"custom-header"}, savedHeaderKeyNames)
}

func TestInternalMetadataToHTTPHeaderStripsConnectionNominated(t *testing.T) {
	fakeMetadata := map[string]*internalv1pb.ListStringValue{
		"Connection":      {Values: []string{"X-Foo, X-Bar"}},
		"X-Foo":           {Values: []string{"should-be-stripped"}},
		"X-Bar":           {Values: []string{"should-be-stripped"}},
		"X-Custom-Header": {Values: []string{"should-survive"}},
	}

	savedHeaderKeyNames := []string{}
	ctx := t.Context()
	InternalMetadataToHTTPHeader(ctx, fakeMetadata, func(k, v string) {
		savedHeaderKeyNames = append(savedHeaderKeyNames, k)
	})

	assert.Equal(t, []string{"x-custom-header"}, savedHeaderKeyNames)
}

func TestInternalMetadataToHTTPHeaderStripsConnectionNominatedMixedCase(t *testing.T) {
	fakeMetadata := map[string]*internalv1pb.ListStringValue{
		"CoNnEcTiOn":      {Values: []string{"X-Foo"}},
		"X-Foo":           {Values: []string{"should-be-stripped"}},
		"X-Custom-Header": {Values: []string{"should-survive"}},
	}

	savedHeaderKeyNames := []string{}
	ctx := t.Context()
	InternalMetadataToHTTPHeader(ctx, fakeMetadata, func(k, v string) {
		savedHeaderKeyNames = append(savedHeaderKeyNames, k)
	})

	assert.Equal(t, []string{"x-custom-header"}, savedHeaderKeyNames)
}

func TestInternalMetadataToHTTPHeaderKeepsConnectionNominatedDaprHeaders(t *testing.T) {
	fakeMetadata := map[string]*internalv1pb.ListStringValue{
		"Connection":               {Values: []string{"dapr-reentrancy-id, X-Foo", "DAPR-ACTOR-ACTIVATION-ID"}},
		"Dapr-Reentrancy-Id":       {Values: []string{"r1"}},
		"Dapr-Actor-Activation-Id": {Values: []string{"a1"}},
		"X-Foo":                    {Values: []string{"should-be-stripped"}},
	}

	saved := map[string]string{}
	InternalMetadataToHTTPHeader(t.Context(), fakeMetadata, func(k, v string) {
		saved[k] = v
	})

	assert.Equal(t, map[string]string{
		"dapr-reentrancy-id":       "r1",
		"dapr-actor-activation-id": "a1",
	}, saved)
}

func TestIsJSONContentType(t *testing.T) {
	contentTypeTests := []struct {
		in  string
		out bool
	}{
		{"application/json", true},
		{"text/plains; charset=utf-8", false},
		{"application/json; charset=utf-8", true},
	}

	for _, tt := range contentTypeTests {
		t.Run(tt.in, func(t *testing.T) {
			assert.Equal(t, tt.out, IsJSONContentType(tt.in))
		})
	}
}

func TestInternalMetadataToGrpcMetadata(t *testing.T) {
	httpHeaders := map[string]*internalv1pb.ListStringValue{
		"Host": {
			Values: []string{"localhost"},
		},
		"Content-Type": {
			Values: []string{"application/json"},
		},
		"Content-Length": {
			Values: []string{"2000"},
		},
		"Connection": {
			Values: []string{"keep-alive"},
		},
		"Keep-Alive": {
			Values: []string{"timeout=5", "max=1000"},
		},
		"Proxy-Connection": {
			Values: []string{"keep-alive"},
		},
		"Transfer-Encoding": {
			Values: []string{"gzip", "chunked"},
		},
		"Upgrade": {
			Values: []string{"WebSocket"},
		},
		"Accept-Encoding": {
			Values: []string{"gzip, deflate"},
		},
		"User-Agent": {
			Values: []string{"Go-http-client/1.1"},
		},
	}

	ctx := t.Context()

	t.Run("without http header conversion for http headers", func(t *testing.T) {
		convertedMD := InternalMetadataToGrpcMetadata(ctx, httpHeaders, false)
		// always trace header is returned
		assert.Equal(t, 11, convertedMD.Len())

		testHeaders := []struct {
			key      string
			expected string
		}{
			{"host", "localhost"},
			{"connection", "keep-alive"},
			{"content-length", "2000"},
			{"content-type", "application/json"},
			{"keep-alive", "timeout=5"},
			{"proxy-connection", "keep-alive"},
			{"transfer-encoding", "gzip"},
			{"upgrade", "WebSocket"},
			{"accept-encoding", "gzip, deflate"},
			{"user-agent", "Go-http-client/1.1"},
		}

		for _, ht := range testHeaders {
			assert.Equal(t, ht.expected, convertedMD[ht.key][0])
		}
	})

	t.Run("with http header conversion for http headers", func(t *testing.T) {
		convertedMD := InternalMetadataToGrpcMetadata(ctx, httpHeaders, true)
		// always trace header is returned
		assert.Equal(t, 11, convertedMD.Len())

		testHeaders := []struct {
			key      string
			expected string
		}{
			{"dapr-host", "localhost"},
			{"dapr-connection", "keep-alive"},
			{"dapr-content-length", "2000"},
			{"dapr-content-type", "application/json"},
			{"dapr-keep-alive", "timeout=5"},
			{"dapr-proxy-connection", "keep-alive"},
			{"dapr-transfer-encoding", "gzip"},
			{"dapr-upgrade", "WebSocket"},
			{"accept-encoding", "gzip, deflate"},
			{"user-agent", "Go-http-client/1.1"},
		}

		for _, ht := range testHeaders {
			assert.Equal(t, ht.expected, convertedMD[ht.key][0])
		}
	})

	t.Run("with http header conversion for lowercase and mixed-case http headers", func(t *testing.T) {
		lowercaseHeaders := map[string]*internalv1pb.ListStringValue{
			"host": {
				Values: []string{"localhost"},
			},
			"content-type": {
				Values: []string{"application/json"},
			},
			"connection": {
				Values: []string{"keep-alive"},
			},
			"transfer-encoding": {
				Values: []string{"gzip"},
			},
			"upgrade": {
				Values: []string{"websocket"},
			},
			"cookie": {
				Values: []string{"session=123"},
			},
			"user-agent": {
				Values: []string{"curl/8.1.0"},
			},
			"CoNtEnT-LeNgTh": {
				Values: []string{"100"},
			},
			"PrOxY-CoNnEcTiOn": {
				Values: []string{"close"},
			},
			"KeEp-AlIvE": {
				Values: []string{"timeout=5"},
			},
			"DaTe": {
				Values: []string{"Wed, 21 Oct 2026 07:28:00 GMT"},
			},
		}

		convertedMD := InternalMetadataToGrpcMetadata(ctx, lowercaseHeaders, true)
		assert.Equal(t, "localhost", convertedMD["dapr-host"][0])
		assert.Equal(t, "application/json", convertedMD["dapr-content-type"][0])
		assert.Equal(t, "keep-alive", convertedMD["dapr-connection"][0])
		assert.Equal(t, "gzip", convertedMD["dapr-transfer-encoding"][0])
		assert.Equal(t, "websocket", convertedMD["dapr-upgrade"][0])
		assert.Equal(t, "session=123", convertedMD["dapr-cookie"][0])
		assert.Equal(t, "curl/8.1.0", convertedMD["user-agent"][0])
		assert.Equal(t, "100", convertedMD["dapr-content-length"][0])
		assert.Equal(t, "close", convertedMD["dapr-proxy-connection"][0])
		assert.Equal(t, "timeout=5", convertedMD["dapr-keep-alive"][0])
		assert.Equal(t, "Wed, 21 Oct 2026 07:28:00 GMT", convertedMD["dapr-date"][0])
		assert.Empty(t, convertedMD["host"])
		assert.Empty(t, convertedMD["connection"])
		assert.Empty(t, convertedMD["cookie"])
		assert.Empty(t, convertedMD["date"])
	})

	keyBinValue := []byte{100, 50}
	keyBinEncodedValue := base64.StdEncoding.EncodeToString(keyBinValue)

	traceBinValue := []byte{10, 30, 50, 60}
	traceBinValueEncodedValue := base64.StdEncoding.EncodeToString(traceBinValue)

	grpcMetadata := map[string]*internalv1pb.ListStringValue{
		"content-type": {
			Values: []string{"application/grpc"},
		},
		":authority": {
			Values: []string{"localhost"},
		},
		"grpc-timeout": {
			Values: []string{"1S"},
		},
		"grpc-encoding": {
			Values: []string{"gzip, deflate"},
		},
		"authorization": {
			Values: []string{"bearer token"},
		},
		"grpc-trace-bin": {
			Values: []string{traceBinValueEncodedValue},
		},
		"my-metadata": {
			Values: []string{"value1", "value2", "value3"},
		},
		"key-bin": {
			Values: []string{keyBinEncodedValue, keyBinEncodedValue},
		},
	}

	t.Run("with grpc header conversion for grpc headers", func(t *testing.T) {
		convertedMD := InternalMetadataToGrpcMetadata(ctx, grpcMetadata, true)
		assert.Equal(t, 8, convertedMD.Len())
		assert.Equal(t, "localhost", convertedMD[":authority"][0])
		assert.Equal(t, "1S", convertedMD["grpc-timeout"][0])
		assert.Equal(t, "gzip, deflate", convertedMD["grpc-encoding"][0])
		assert.Equal(t, "bearer token", convertedMD["authorization"][0])
		_, ok := convertedMD["grpc-trace-bin"]
		assert.True(t, ok)
		assert.Equal(t, "value1", convertedMD["my-metadata"][0])
		assert.Equal(t, "value2", convertedMD["my-metadata"][1])
		assert.Equal(t, "value3", convertedMD["my-metadata"][2])
		assert.Equal(t, string(keyBinValue), convertedMD["key-bin"][0])
		assert.Equal(t, string(keyBinValue), convertedMD["key-bin"][1])
		assert.Equal(t, string(traceBinValue), convertedMD["grpc-trace-bin"][0])
	})
}

func TestInternalMetadataEmptyValues(t *testing.T) {
	// A peer can send an InternalInvokeRequest whose metadata entries have no
	// values; they must be skipped rather than indexed.
	emptyMD := map[string]*internalv1pb.ListStringValue{
		"content-type":   {},
		"traceparent":    {},
		"tracestate":     {},
		"grpc-trace-bin": {},
		"baggage":        {Values: []string{}},
		"custom-header":  nil,
	}

	ctx := t.Context()

	t.Run("IsGRPCProtocol", func(t *testing.T) {
		assert.False(t, IsGRPCProtocol(emptyMD))
	})

	// Trace headers are always (re)generated from the context span, so only
	// check that the empty entries themselves are not forwarded.
	notForwarded := []string{"content-type", "baggage", "custom-header"}

	t.Run("InternalMetadataToGrpcMetadata", func(t *testing.T) {
		convertedMD := InternalMetadataToGrpcMetadata(ctx, emptyMD, true)
		for _, k := range notForwarded {
			assert.NotContains(t, convertedMD, k)
		}
	})

	t.Run("InternalMetadataToHTTPHeader", func(t *testing.T) {
		saved := map[string][]string{}
		InternalMetadataToHTTPHeader(ctx, emptyMD, func(k, v string) {
			saved[k] = append(saved[k], v)
		})
		for _, k := range notForwarded {
			assert.NotContains(t, saved, k)
		}
	})
}

func TestErrorFromHTTPResponseCode(t *testing.T) {
	t.Run("OK", func(t *testing.T) {
		// act
		err := ErrorFromHTTPResponseCode(200, "OK")

		// assert
		require.NoError(t, err)
	})

	t.Run("Created", func(t *testing.T) {
		// act
		err := ErrorFromHTTPResponseCode(201, "Created")

		// assert
		require.NoError(t, err)
	})

	t.Run("NotFound", func(t *testing.T) {
		// act
		err := ErrorFromHTTPResponseCode(404, "Not Found")

		// assert
		s, ok := status.FromError(err)
		assert.True(t, ok)
		assert.Equal(t, codes.NotFound, s.Code())
		assert.Equal(t, "Not Found", s.Message())
		errInfo := (s.Details()[0]).(*epb.ErrorInfo)
		assert.Equal(t, "404", errInfo.GetMetadata()[errorInfoHTTPCodeMetadata])
		assert.Equal(t, "Not Found", errInfo.GetMetadata()[errorInfoHTTPErrorMetadata])
	})

	t.Run("Internal Server Error", func(t *testing.T) {
		// act
		err := ErrorFromHTTPResponseCode(500, "HTTPExtensions is not given")

		// assert
		s, ok := status.FromError(err)
		assert.True(t, ok)
		assert.Equal(t, codes.Unknown, s.Code())
		assert.Equal(t, "Internal Server Error", s.Message())
		errInfo := (s.Details()[0]).(*epb.ErrorInfo)
		assert.Equal(t, "500", errInfo.GetMetadata()[errorInfoHTTPCodeMetadata])
		assert.Equal(t, "HTTPExtensions is not given", errInfo.GetMetadata()[errorInfoHTTPErrorMetadata])
	})

	t.Run("Truncate error message", func(t *testing.T) {
		longMessage := strings.Repeat("test", 30)

		// act
		err := ErrorFromHTTPResponseCode(500, longMessage)

		// assert
		s, _ := status.FromError(err)
		errInfo := (s.Details()[0]).(*epb.ErrorInfo)
		assert.Len(t, errInfo.GetMetadata()[errorInfoHTTPErrorMetadata], 63)
	})
}

func TestErrorFromInternalStatus(t *testing.T) {
	expected := status.New(codes.Internal, "Internal Service Error")
	expected.WithDetails(
		&epb.DebugInfo{
			StackEntries: []string{
				"first stack",
				"second stack",
			},
		},
	)

	internal := &internalv1pb.Status{
		Code:    expected.Proto().GetCode(),
		Message: expected.Proto().GetMessage(),
		Details: expected.Proto().GetDetails(),
	}

	expected.Message()

	// act
	statusError := ErrorFromInternalStatus(internal)

	// assert
	actual, ok := status.FromError(statusError)
	assert.True(t, ok)
	assert.Equal(t, expected.Code(), actual.Code())
	assert.Equal(t, expected.Message(), actual.Message())
	assert.Equal(t, expected.Details(), actual.Details())
}

func TestProtobufToJSON(t *testing.T) {
	tpb := &epb.DebugInfo{
		StackEntries: []string{
			"first stack",
			"second stack",
		},
	}

	jsonBody, err := ProtobufToJSON(tpb)
	require.NoError(t, err)
	t.Log(string(jsonBody))

	// protojson produces different indentation space based on OS
	// For linux
	comp1 := string(jsonBody) == "{\"stackEntries\":[\"first stack\",\"second stack\"]}"
	// For mac and windows
	comp2 := string(jsonBody) == "{\"stackEntries\":[\"first stack\", \"second stack\"]}"
	assert.True(t, comp1 || comp2)
}

func TestWithCustomGrpcMetadata(t *testing.T) {
	customMetadataKey := func(i int) string {
		return fmt.Sprintf("customMetadataKey%d", i)
	}
	customMetadataValue := func(i int) string {
		return fmt.Sprintf("customMetadataValue%d", i)
	}

	numMetadata := 10
	md := make(map[string]string, numMetadata)
	for i := range numMetadata {
		md[customMetadataKey(i)] = customMetadataValue(i)
	}

	ctx := t.Context()
	ctx = WithCustomGRPCMetadata(ctx, md)

	ctxMd, ok := metadata.FromOutgoingContext(ctx)
	assert.True(t, ok)

	for i := range numMetadata {
		val, ok := ctxMd[strings.ToLower(customMetadataKey(i))]
		assert.True(t, ok)
		// We assume only 1 value per key as the input map can only support string -> string mapping.
		assert.Equal(t, customMetadataValue(i), val[0])
	}
}
