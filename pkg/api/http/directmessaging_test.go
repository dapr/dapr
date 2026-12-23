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

//nolint:goconst
package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	epb "google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/dapr/dapr/pkg/api/http/consts"
	"github.com/dapr/dapr/pkg/api/universal"
	"github.com/dapr/dapr/pkg/channel"
	httpchannel "github.com/dapr/dapr/pkg/channel/http"
	"github.com/dapr/dapr/pkg/config"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	daprt "github.com/dapr/dapr/pkg/testing"
	"github.com/dapr/kit/logger"
)

func TestV1DirectMessagingEndpoints(t *testing.T) {
	mockDirectMessaging := new(daprt.MockDirectMessaging)

	compStore := compstore.New()
	fakeServer := newFakeHTTPServer()
	testAPI := &api{
		directMessaging: mockDirectMessaging,
		universal: universal.New(universal.Options{
			CompStore:  compStore,
			Resiliency: resiliency.New(nil),
		}),
	}
	fakeServer.StartServer(testAPI.constructDirectMessagingEndpoints(), nil)

	t.Run("Invoke direct messaging without querystring - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "fakeAppID"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging with a response the status of which cannot be written - 500", func(t *testing.T) {
		for name, st := range map[string]*internalv1pb.Status{
			"no status":      nil,
			"code over 999":  {Code: 1000},
			"negative code":  {Code: -1},
			"code under 100": {Code: 99},
		} {
			res, err := invokev1.InternalInvokeResponse(&internalv1pb.InternalInvokeResponse{Status: st})
			require.NoError(t, err, name)

			mockDirectMessaging.Calls = nil // reset call count
			mockDirectMessaging.
				On(
					"Invoke",
					mock.MatchedBy(matchContextInterface),
					mock.MatchedBy(func(b string) bool {
						return b == "fakeAppID"
					}),
					mock.AnythingOfType("*v1.InvokeMethodRequest"),
				).
				Return(res, nil).
				Once()

			resp := fakeServer.DoRequest("POST", "v1.0/invoke/fakeAppID/method/fakeMethod", []byte("fakeData"), nil)

			mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
			assert.Equal(t, 500, resp.StatusCode, name)
		}
	})

	t.Run("Invoke direct messaging without querystring for external invocation - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		// Double slash added on purpose
		apiPath := "v1.0//invoke/http://api.github.com/method/fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "http://api.github.com"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging without querystring for external invocation again - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/http://123.45.67.89:3000/method/fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "http://123.45.67.89:3000"
				}),
				mock.MatchedBy(func(req *invokev1.InvokeMethodRequest) bool {
					msg := req.Message()
					if msg.GetMethod() != "fakeMethod" {
						return false
					}
					if msg.GetHttpExtension().GetVerb() != commonv1.HTTPExtension_POST {
						return false
					}
					return true
				}),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging without querystring - 201 Created", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponseWithStatusCode(http.StatusCreated)
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "fakeAppID"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 201, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging without querystring for external invocation - 201 Created", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponseWithStatusCode(http.StatusCreated)
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/http://api.github.com/method/fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "http://api.github.com"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 201, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging with dapr-app-id in header - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "fakeAppID"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil, "dapr-app-id", "fakeAppID")

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging with headers for external invocation - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/http://api.github.com/method/fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "http://api.github.com"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil, "Authorization", "token sometoken", "Accept-Language", "en-US")

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging with dapr-app-id in basic auth - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "fakeAppID"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.doRequest("dapr-app-id:fakeAppID", "POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging with InvalidArgument Response - 400 Bad request", func(t *testing.T) {
		d := &epb.ErrorInfo{
			Reason: "fakeReason",
		}
		details, _ := anypb.New(d)

		fakeInternalErrorResponse := invokev1.NewInvokeMethodResponse(
			int32(codes.InvalidArgument),
			"InvalidArgument",
			[]*anypb.Any{details},
		)
		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod"
		fakeData := []byte("fakeData")
		defer fakeInternalErrorResponse.Close()

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				"fakeAppID",
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeInternalErrorResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 400, resp.StatusCode)

		// protojson produces different indentation space based on OS
		// For linux
		comp1 := string(resp.RawBody) == `{"code":3,"message":"InvalidArgument","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"fakeReason"}]}`
		// For mac and windows
		comp2 := string(resp.RawBody) == `{"code":3, "message":"InvalidArgument", "details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo", "reason":"fakeReason"}]}`
		assert.True(t, comp1 || comp2)
	})

	t.Run("Invoke direct messaging with InvalidArgument Response for external invocation - 400 Bad request", func(t *testing.T) {
		d := &epb.ErrorInfo{
			Reason: "fakeReason",
		}
		details, _ := anypb.New(d)

		fakeInternalErrorResponse := invokev1.NewInvokeMethodResponse(
			int32(codes.InvalidArgument),
			"InvalidArgument",
			[]*anypb.Any{details},
		)
		apiPath := "v1.0/invoke/http://api.github.com/method/fakeMethod"
		fakeData := []byte("fakeData")
		defer fakeInternalErrorResponse.Close()

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				"http://api.github.com",
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeInternalErrorResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 400, resp.StatusCode)

		// protojson produces different indentation space based on OS
		// For linux
		comp1 := string(resp.RawBody) == `{"code":3,"message":"InvalidArgument","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"fakeReason"}]}`
		// For mac and windows
		comp2 := string(resp.RawBody) == `{"code":3, "message":"InvalidArgument", "details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo", "reason":"fakeReason"}]}`
		assert.True(t, comp1 || comp2)
	})

	t.Run("Invoke direct messaging with malformed status response", func(t *testing.T) {
		malformedDetails := &anypb.Any{TypeUrl: "malformed"}
		fakeInternalErrorResponse := invokev1.NewInvokeMethodResponse(int32(codes.Internal), "InternalError", []*anypb.Any{malformedDetails})
		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod"
		fakeData := []byte("fakeData")
		defer fakeInternalErrorResponse.Close()

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				"fakeAppID",
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeInternalErrorResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 500, resp.StatusCode)
		assert.Truef(t, strings.HasPrefix(string(resp.RawBody), "{\"errorCode\":\"ERR_MALFORMED_RESPONSE\",\"message\":\""), "code not found in response: %v", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging with malformed status response for external invocation", func(t *testing.T) {
		malformedDetails := &anypb.Any{TypeUrl: "malformed"}
		fakeInternalErrorResponse := invokev1.NewInvokeMethodResponse(int32(codes.Internal), "InternalError", []*anypb.Any{malformedDetails})
		apiPath := "v1.0/invoke/http://api.github.com/method/fakeMethod"
		fakeData := []byte("fakeData")
		defer fakeInternalErrorResponse.Close()

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				"http://api.github.com",
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeInternalErrorResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 500, resp.StatusCode)
		assert.True(t, strings.HasPrefix(string(resp.RawBody), "{\"errorCode\":\"ERR_MALFORMED_RESPONSE\",\"message\":\""))
	})

	t.Run("Invoke direct messaging with querystring - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod?param1=val1&param2=val2"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "fakeAppID"
				}),
				mock.MatchedBy(func(imr *invokev1.InvokeMethodRequest) bool {
					if imr == nil {
						return false
					}

					msg := imr.Message()
					if msg.GetMethod() != "fakeMethod" {
						return false
					}

					if imr.EncodeHTTPQueryString() != "param1=val1&param2=val2" {
						return false
					}

					return true
				}),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging with querystring for external invocation - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/http://api.github.com/method/fakeMethod?param1=val1&param2=val2"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "http://api.github.com"
				}),
				mock.MatchedBy(func(imr *invokev1.InvokeMethodRequest) bool {
					if imr == nil {
						return false
					}

					msg := imr.Message()
					if msg.GetMethod() != "fakeMethod" {
						return false
					}

					if imr.EncodeHTTPQueryString() != "param1=val1&param2=val2" {
						return false
					}

					return true
				}),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging - HEAD - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod?param1=val1&param2=val2"

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "fakeAppID"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("HEAD", apiPath, nil, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, []byte{}, resp.RawBody) // Empty body for HEAD
	})

	t.Run("Invoke direct messaging route '/' - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/fakeAppID/method/"

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "fakeAppID"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("GET", apiPath, nil, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke direct messaging route '/' for external invocation - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		apiPath := "v1.0/invoke/http://api.github.com/method/"

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "http://api.github.com"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(fakeDirectMessageResponse, nil).
			Once()

		// act
		resp := fakeServer.DoRequest("GET", apiPath, nil, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, "fakeDirectMessageResponse", string(resp.RawBody))
	})

	t.Run("Invoke returns error - 500 ERR_DIRECT_INVOKE", func(t *testing.T) {
		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod?param1=val1&param2=val2"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "fakeAppID"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(nil, errors.New("UPSTREAM_ERROR")).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 500, resp.StatusCode)
		assert.Equal(t, "ERR_DIRECT_INVOKE", resp.ErrorBody["errorCode"])
	})

	t.Run("Invoke returns error - 500 ERR_DIRECT_INVOKE for external invocation", func(t *testing.T) {
		apiPath := "v1.0/invoke/http://api.github.com/method/fakeMethod?param1=val1&param2=val2"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "http://api.github.com"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(nil, errors.New("UPSTREAM_ERROR")).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 500, resp.StatusCode)
		assert.Equal(t, "ERR_DIRECT_INVOKE", resp.ErrorBody["errorCode"])
	})

	t.Run("Invoke returns error - 403 ERR_DIRECT_INVOKE", func(t *testing.T) {
		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod?param1=val1&param2=val2"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "fakeAppID"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(nil, status.Errorf(codes.PermissionDenied, "Permission Denied")).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 403, resp.StatusCode)
		assert.Equal(t, "ERR_DIRECT_INVOKE", resp.ErrorBody["errorCode"])
	})

	t.Run("Invoke returns error - 403 ERR_DIRECT_INVOKE for external invocation", func(t *testing.T) {
		apiPath := "v1.0/invoke/http://api.github.com/method/fakeMethod?param1=val1&param2=val2"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count

		mockDirectMessaging.
			On(
				"Invoke",
				mock.MatchedBy(matchContextInterface),
				mock.MatchedBy(func(b string) bool {
					return b == "http://api.github.com"
				}),
				mock.AnythingOfType("*v1.InvokeMethodRequest"),
			).
			Return(nil, status.Errorf(codes.PermissionDenied, "Permission Denied")).
			Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 403, resp.StatusCode)
		assert.Equal(t, "ERR_DIRECT_INVOKE", resp.ErrorBody["errorCode"])
	})

	fakeServer.Shutdown()
}

func TestV1DirectMessagingEndpointsWithTracer(t *testing.T) {
	mockDirectMessaging := new(daprt.MockDirectMessaging)

	fakeServer := newFakeHTTPServer()

	var buffer string
	spec := config.TracingSpec{SamplingRate: "1"}

	createExporters(&buffer)

	compStore := compstore.New()
	testAPI := &api{
		directMessaging: mockDirectMessaging,
		tracingSpec:     spec,
		universal: universal.New(universal.Options{
			CompStore:  compStore,
			Resiliency: resiliency.New(nil),
		}),
	}
	fakeServer.StartServer(testAPI.constructDirectMessagingEndpoints(), &fakeHTTPServerOptions{
		spec: &spec,
	})

	t.Run("Invoke direct messaging without querystring - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		buffer = ""
		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count
		mockDirectMessaging.On(
			"Invoke",
			mock.MatchedBy(matchContextInterface),
			mock.MatchedBy(func(b string) bool {
				return b == "fakeAppID"
			}),
			mock.AnythingOfType("*v1.InvokeMethodRequest"),
		).Return(fakeDirectMessageResponse, nil).Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
	})

	t.Run("Invoke direct messaging with dapr-app-id - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		buffer = ""
		apiPath := "fakeMethod"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count
		mockDirectMessaging.On(
			"Invoke",
			mock.MatchedBy(matchContextInterface),
			mock.MatchedBy(func(b string) bool {
				return b == "fakeAppID"
			}),
			mock.AnythingOfType("*v1.InvokeMethodRequest"),
		).Return(fakeDirectMessageResponse, nil).Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil, "dapr-app-id", "fakeAppID")

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
	})

	t.Run("Invoke direct messaging with querystring - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		buffer = ""
		apiPath := "v1.0/invoke/fakeAppID/method/fakeMethod?param1=val1&param2=val2"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count
		mockDirectMessaging.On(
			"Invoke",
			mock.MatchedBy(matchContextInterface),
			mock.MatchedBy(func(b string) bool {
				return b == "fakeAppID"
			}),
			mock.MatchedBy(func(imr *invokev1.InvokeMethodRequest) bool {
				if imr == nil {
					return false
				}

				msg := imr.Message()
				if msg.GetMethod() != "fakeMethod" {
					return false
				}

				if imr.EncodeHTTPQueryString() != "param1=val1&param2=val2" {
					return false
				}

				return true
			}),
		).Return(fakeDirectMessageResponse, nil).Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
	})

	t.Run("Invoke direct messaging with querystring and app-id in header - 200 OK", func(t *testing.T) {
		fakeDirectMessageResponse := getFakeDirectMessageResponse()
		defer fakeDirectMessageResponse.Close()

		buffer = ""
		apiPath := "fakeMethod?param1=val1&param2=val2"
		fakeData := []byte("fakeData")

		mockDirectMessaging.Calls = nil // reset call count
		mockDirectMessaging.On(
			"Invoke",
			mock.MatchedBy(matchContextInterface),
			mock.MatchedBy(func(b string) bool {
				return b == "fakeAppID"
			}),
			mock.MatchedBy(func(imr *invokev1.InvokeMethodRequest) bool {
				if imr == nil {
					return false
				}

				msg := imr.Message()
				if msg.GetMethod() != "fakeMethod" {
					return false
				}

				if imr.EncodeHTTPQueryString() != "param1=val1&param2=val2" {
					return false
				}

				return true
			}),
		).Return(fakeDirectMessageResponse, nil).Once()

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil, "dapr-app-id", "fakeAppID")

		// assert
		mockDirectMessaging.AssertNumberOfCalls(t, "Invoke", 1)
		assert.Equal(t, 200, resp.StatusCode)
	})

	fakeServer.Shutdown()
}

func TestV1DirectMessagingEndpointsWithResiliency(t *testing.T) {
	failingDirectMessaging := &daprt.FailingDirectMessaging{
		Failure: daprt.NewFailure(
			map[string]int{
				"failingKey":        1,
				"extraFailingKey":   3,
				"circuitBreakerKey": 10,
			},
			map[string]time.Duration{
				"timeoutKey": time.Second * 30,
			},
			map[string]int{},
		),
	}

	fakeServer := newFakeHTTPServer()
	compStore := compstore.New()
	testAPI := &api{
		directMessaging: failingDirectMessaging,
		universal: universal.New(universal.Options{
			CompStore:  compStore,
			Resiliency: resiliency.FromConfigurations(logger.NewLogger("messaging.test"), testResiliency),
		}),
	}
	fakeServer.StartServer(testAPI.constructDirectMessagingEndpoints(), nil)

	t.Run("Test invoke direct message does not retry on 200", func(t *testing.T) {
		apiPath := "v1.0/invoke/failingApp/method/fakeMethod"
		fakeData := []byte("allgood")

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, 1, failingDirectMessaging.Failure.CallCount("allgood"))
		assert.Equal(t, fakeData, resp.RawBody)
	})

	t.Run("Test invoke direct message does not retry on 2xx", func(t *testing.T) {
		failingDirectMessaging.SuccessStatusCode = 201
		defer func() {
			failingDirectMessaging.SuccessStatusCode = 0
		}()

		apiPath := "v1.0/invoke/failingApp/method/fakeMethod"
		fakeData := []byte("allgood2")

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		assert.Equal(t, 201, resp.StatusCode)
		assert.Equal(t, 1, failingDirectMessaging.Failure.CallCount("allgood2"))
		assert.Equal(t, fakeData, resp.RawBody)
	})

	t.Run("Test invoke direct message retries with resiliency", func(t *testing.T) {
		apiPath := "v1.0/invoke/failingApp/method/fakeMethod"
		fakeData := []byte("failingKey")

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		assert.Equal(t, 200, resp.StatusCode)
		assert.Equal(t, 2, failingDirectMessaging.Failure.CallCount("failingKey"))
	})

	t.Run("Test invoke direct message retries on unsuccessful statuscode with resiliency", func(t *testing.T) {
		failingDirectMessaging.SuccessStatusCode = 450
		defer func() {
			failingDirectMessaging.SuccessStatusCode = 0
		}()
		apiPath := "v1.0/invoke/failingApp/method/fakeMethod"
		fakeData := []byte("failingKey2")

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil, "header1", "val1")

		assert.Equal(t, 450, resp.StatusCode)
		assert.Equal(t, 2, failingDirectMessaging.Failure.CallCount("failingKey2"))
		assert.Equal(t, string(fakeData), string(resp.RawBody))
		assert.Equal(t, "val1", resp.RawHeader.Get("header1"))
		assert.Equal(t, "application/json", resp.ContentType)
	})

	t.Run("Test invoke direct message streams unsuccessful response larger than max body size without retrying", func(t *testing.T) {
		failingDirectMessaging.SuccessStatusCode = 450
		testAPI.maxRequestBodySize = 8
		defer func() {
			failingDirectMessaging.SuccessStatusCode = 0
			testAPI.maxRequestBodySize = 0
		}()
		apiPath := "v1.0/invoke/failingApp/method/fakeMethod"
		fakeData := []byte("errorBodyTooLarge")

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil, "header1", "val1")

		assert.Equal(t, 450, resp.StatusCode)
		assert.Equal(t, 1, failingDirectMessaging.Failure.CallCount("errorBodyTooLarge"))
		assert.Equal(t, string(fakeData), string(resp.RawBody))
		assert.Equal(t, "val1", resp.RawHeader.Get("header1"))
		assert.Equal(t, "application/json", resp.ContentType)
	})

	t.Run("Test invoke direct message fails with timeout", func(t *testing.T) {
		apiPath := "v1.0/invoke/failingApp/method/fakeMethod"
		fakeData := []byte("timeoutKey")

		// act
		start := time.Now()
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)
		end := time.Now()

		assert.Equal(t, 500, resp.StatusCode)
		assert.Equal(t, 2, failingDirectMessaging.Failure.CallCount("timeoutKey"))
		assert.Less(t, end.Sub(start), time.Second*30)
	})

	t.Run("Test invoke direct messages fails after exhausting retries", func(t *testing.T) {
		apiPath := "v1.0/invoke/failingApp/method/fakeMethod"
		fakeData := []byte("extraFailingKey")

		// act
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)

		assert.Equal(t, 500, resp.StatusCode)
		assert.Equal(t, 2, failingDirectMessaging.Failure.CallCount("extraFailingKey"))
	})

	t.Run("Test invoke direct messages can trip circuit breaker", func(t *testing.T) {
		apiPath := "v1.0/invoke/circuitBreakerApp/method/fakeMethod"
		fakeData := []byte("circuitBreakerKey")

		// Circuit Breaker trips on the 5th failure, stopping retries.
		resp := fakeServer.DoRequest("POST", apiPath, fakeData, nil)
		assert.Equal(t, 500, resp.StatusCode)
		assert.Equal(t, 5, failingDirectMessaging.Failure.CallCount("circuitBreakerKey"))

		// Request occurs when the circuit breaker is open, which shouldn't even hit the app.
		resp = fakeServer.DoRequest("POST", apiPath, fakeData, nil)
		assert.Equal(t, 500, resp.StatusCode)
		assert.Contains(t, string(resp.RawBody), "circuit breaker is open", "Should have received a circuit breaker open error.")
		assert.Equal(t, 5, failingDirectMessaging.Failure.CallCount("circuitBreakerKey"))
	})

	fakeServer.Shutdown()
}

type sseTransport struct {
	body  io.ReadCloser
	calls atomic.Int32
}

func (s *sseTransport) RoundTrip(*http.Request) (*http.Response, error) {
	body := s.body
	if s.calls.Add(1) > 1 {
		body = io.NopCloser(strings.NewReader("data: retry\n\n"))
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}, "X-Stream": {"events"}},
		Body:       body,
	}, nil
}

type localSSEChannel struct {
	channel.AppChannel
}

func (c localSSEChannel) Invoke(ctx context.Context, _ string, req *invokev1.InvokeMethodRequest) (*invokev1.InvokeMethodResponse, error) {
	return c.InvokeMethod(ctx, req, "")
}

func TestDirectMessageHTTPChannelSSE(t *testing.T) {
	for _, mode := range []string{
		"complete", "empty", "cancel", "timeout", "timeout before first event",
		"retry before first event", "unsupported streaming",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testResiliency.DeepCopy()
				app := cfg.Spec.Targets.Apps["failingApp"]
				if mode != "retry before first event" {
					app.Retry = ""
				}
				cfg.Spec.Targets.Apps["failingApp"] = app
				store := compstore.New()
				reader, writer := io.Pipe()
				defer writer.Close()
				transport := &sseTransport{body: reader}
				ch, err := httpchannel.CreateHTTPChannel(httpchannel.ChannelConfiguration{
					Client:     &http.Client{Transport: transport},
					Endpoint:   "http://app",
					CompStore:  store,
					Middleware: func(next http.Handler) http.Handler { return next },
				})
				require.NoError(t, err)
				a := &api{
					directMessaging: localSSEChannel{ch},
					universal: universal.New(universal.Options{
						CompStore:  store,
						Resiliency: resiliency.FromConfigurations(logger.NewLogger("test"), cfg),
					}),
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1.0/invoke/failingApp/method/events", nil)
				req.Header.Set("Accept", "text/event-stream")
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					var dst http.ResponseWriter = rec
					if mode == "unsupported streaming" {
						dst = struct{ http.ResponseWriter }{rec}
					}
					a.onDirectMessage(dst, req)
				}()

				if mode == "unsupported streaming" {
					require.NoError(t, writer.Close())
					<-done
					assert.Equal(t, http.StatusInternalServerError, rec.Code)
					assert.Contains(t, rec.Body.String(), "Streaming unsupported!")
					return
				}

				if mode == "timeout before first event" || mode == "retry before first event" {
					<-done
					synctest.Wait()
					if mode == "retry before first event" {
						assert.Equal(t, int32(2), transport.calls.Load())
						assert.Equal(t, http.StatusOK, rec.Code)
						assert.Equal(t, "data: retry\n\n", rec.Body.String())
						assert.True(t, rec.Flushed)
					} else {
						assert.Equal(t, int32(1), transport.calls.Load())
						assert.Equal(t, http.StatusInternalServerError, rec.Code)
						assert.Contains(t, rec.Body.String(), "ERR_DIRECT_INVOKE")
						assert.Contains(t, rec.Body.String(), "context deadline exceeded")
						assert.Empty(t, rec.Header().Get("X-Stream"))
					}
					rec.Flushed = false
					before := rec.Body.String()
					_, err = io.WriteString(writer, "data: late\n\n")
					require.NoError(t, err)
					synctest.Wait()
					assert.Equal(t, before, rec.Body.String())
					assert.False(t, rec.Flushed)
					return
				}

				if mode == "empty" {
					require.NoError(t, writer.Close())
					<-done
					assert.Equal(t, http.StatusOK, rec.Code)
					assert.Equal(t, "events", rec.Header().Get("X-Stream"))
					assert.Empty(t, rec.Body.String())
					return
				}

				first := "data: first\n\n"
				if mode == "complete" {
					first = "data: " + strings.Repeat("x", 8192) + "\n\n"
				}
				_, err = io.WriteString(writer, first)
				require.NoError(t, err)
				synctest.Wait()
				require.True(t, rec.Flushed)
				require.Equal(t, first, rec.Body.String())
				require.Equal(t, "events", rec.Header().Get("X-Stream"))
				if mode == "complete" {
					require.NoError(t, writer.Close())
					<-done
					assert.Equal(t, first, rec.Body.String())
					return
				}

				// The channel is blocked reading the next event when the handler returns.
				before := time.Now()
				if mode == "cancel" {
					cancel()
				}
				<-done
				if mode == "cancel" {
					assert.Equal(t, time.Duration(0), time.Since(before))
				}
				synctest.Wait()
				rec.Flushed = false
				_, err = io.WriteString(writer, "data: late\n\n")
				require.NoError(t, err)
				require.NoError(t, writer.Close())
				synctest.Wait()
				assert.Equal(t, first, rec.Body.String())
				assert.False(t, rec.Flushed)
			})
		})
	}
}

func TestDirectMessageSSEUpstreamFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		streamed bool
	}{
		{name: "streamed request", streamed: true},
		{name: "oversized error response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testResiliency.DeepCopy()
			app := cfg.Spec.Targets.Apps["circuitBreakerApp"]
			app.Retry = ""
			app.Timeout = ""
			cfg.Spec.Targets.Apps["circuitBreakerApp"] = app
			dm := new(daprt.MockDirectMessaging)
			a := &api{
				directMessaging:    dm,
				maxRequestBodySize: 3,
				universal: universal.New(universal.Options{
					CompStore:  compstore.New(),
					Resiliency: resiliency.FromConfigurations(logger.NewLogger("test"), cfg),
				}),
			}
			const path = "/v1.0/invoke/circuitBreakerApp/method/events"
			// Five consecutive failures trip simpleCB. The writer cannot flush SSE.
			for range 5 {
				dm.On("Invoke", mock.Anything, "circuitBreakerApp", mock.Anything).
					Return(getFakeDirectMessageResponseWithStatusCode(http.StatusServiceUnavailable), nil).Once()
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("Accept", "text/event-stream")
				if tc.streamed {
					req.ContentLength = -1
				}
				rec := httptest.NewRecorder()
				a.onDirectMessage(struct{ http.ResponseWriter }{rec}, req)
				assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
				assert.Equal(t, "fakeDirectMessageResponse", rec.Body.String())
			}
			dm.On("Invoke", mock.Anything, "circuitBreakerApp", mock.Anything).
				Return(getFakeDirectMessageResponse(), nil).Maybe()
			probe := httptest.NewRecorder()
			a.onDirectMessage(probe, httptest.NewRequest(http.MethodGet, path, nil))
			assert.Equal(t, http.StatusInternalServerError, probe.Code)
			dm.AssertNumberOfCalls(t, "Invoke", 5)
		})
	}
}

func TestDirectMessageResponseLifetime(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout bool
		retry   bool
		sse     bool
	}{
		{name: "client cancellation"},
		{name: "policy timeout", timeout: true},
		{name: "timeout after first write with retry", timeout: true, retry: true},
		{name: "server-sent events", sse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Use a real policy timeout while the response body is blocked.
				cfg := testResiliency.DeepCopy()
				app := cfg.Spec.Targets.Apps["failingApp"]
				app.Retry = ""
				if tc.retry {
					app.Retry = "singleRetry"
				}
				cfg.Spec.Targets.Apps["failingApp"] = app
				policy := resiliency.FromConfigurations(logger.NewLogger("test"), cfg)

				reader, writer := io.Pipe()
				defer writer.Close()
				dm := new(daprt.MockDirectMessaging)
				dm.On("Invoke", mock.Anything, "failingApp", mock.Anything).
					Return(getFakeDirectMessageResponse().WithRawData(reader), nil).Once()
				dm.On("Invoke", mock.Anything, "failingApp", mock.Anything).
					Return(getFakeDirectMessageResponse(), nil).Maybe()
				a := &api{
					directMessaging: dm,
					universal: universal.New(universal.Options{
						CompStore:  compstore.New(),
						Resiliency: policy,
					}),
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1.0/invoke/failingApp/method/test", nil)
				if tc.sse {
					req.Header.Set("Accept", "text/event-stream")
				}
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					a.onDirectMessage(rec, req)
				}()

				_, err := writer.Write([]byte("first"))
				require.NoError(t, err)
				synctest.Wait()
				require.True(t, rec.Flushed)
				require.Equal(t, "first", rec.Body.String())

				// The handler must return even while the next read is blocked.
				if !tc.timeout {
					cancel()
				}
				<-done
				dm.AssertNumberOfCalls(t, "Invoke", 1)
				rec.Flushed = false
				_, err = writer.Write([]byte("late"))
				require.NoError(t, err)
				require.NoError(t, writer.Close())
				synctest.Wait()
				assert.Equal(t, "first", rec.Body.String())
				assert.False(t, rec.Flushed)
			})
		})
	}
}

// Pause between observing cancellation and claiming the response.
type pausedAttempt struct {
	context.Context
	checked chan struct{}
	resume  chan struct{}
}

func (c *pausedAttempt) Err() error {
	err := c.Context.Err()
	close(c.checked)
	<-c.resume
	return err
}

func TestInvocationResponseWriterRetryDuringStart(t *testing.T) {
	rec := httptest.NewRecorder()
	stream := &invocationResponseWriter{ResponseWriter: rec}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	attempt := &pausedAttempt{ctx, make(chan struct{}), make(chan struct{})}
	started := make(chan error, 1)
	go func() {
		started <- stream.StartSSE(attempt, func(http.Header) {}, []byte("data: first\n\n"))
	}()
	<-attempt.checked
	cancel()

	// An immediate retry must wait for the previous attempt's decision.
	go func() { close(attempt.resume) }()
	assert.False(t, stream.pending())
	require.NoError(t, <-started)
	assert.Equal(t, "data: first\n\n", rec.Body.String())
	assert.True(t, rec.Flushed)
}

func TestInvocationResponseWriterClose(t *testing.T) {
	for _, started := range []bool{false, true} {
		name := "before start"
		if started {
			name = "after successful retry"
		}
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				stream := &invocationResponseWriter{ResponseWriter: w}
				if started {
					err := stream.StartSSE(r.Context(), func(h http.Header) { h.Set("Content-Type", "text/event-stream") }, []byte("data: retry\n\n"))
					assert.NoError(t, err)
				}

				// The expired attempt reaches EOF while the handler is finishing.
				ctx, cancel := context.WithCancel(r.Context())
				cancel()
				attempt := &pausedAttempt{ctx, make(chan struct{}), make(chan struct{})}
				done := make(chan error, 1)
				go func() {
					done <- stream.StartSSE(attempt, func(http.Header) {}, nil)
				}()
				<-attempt.checked
				go func() { close(attempt.resume) }()
				if !stream.close() {
					http.Error(w, "invocation timed out", http.StatusGatewayTimeout)
				}
				assert.ErrorIs(t, <-done, context.Canceled)
			}))
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
			require.NoError(t, err)
			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			if started {
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Equal(t, "data: retry\n\n", string(body))
			} else {
				assert.Equal(t, http.StatusGatewayTimeout, resp.StatusCode)
				assert.Equal(t, "invocation timed out\n", string(body))
			}
		})
	}
}

type blockingFlushWriter struct {
	*httptest.ResponseRecorder
	deadline chan struct{}
	resume   chan struct{}
	cleared  bool
}

func (w *blockingFlushWriter) SetWriteDeadline(deadline time.Time) error {
	if deadline.IsZero() {
		w.cleared = true
	} else if !deadline.After(time.Now()) {
		close(w.deadline)
	}
	return nil
}

func (w *blockingFlushWriter) Flush() {
	select {
	case <-w.resume:
	case <-w.deadline:
	}
	w.ResponseRecorder.Flush()
}

func TestInvocationResponseWriterFinishingFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &blockingFlushWriter{
			ResponseRecorder: httptest.NewRecorder(),
			deadline:         make(chan struct{}),
			resume:           make(chan struct{}),
		}
		stream := &invocationResponseWriter{ResponseWriter: rec}
		require.NoError(t, stream.StartSSE(t.Context(), func(http.Header) {}, nil))
		go stream.Flush()
		synctest.Wait()
		time.AfterFunc(time.Millisecond, func() { close(rec.resume) })
		before := time.Now()
		require.True(t, stream.close())
		assert.Equal(t, time.Millisecond, time.Since(before))
		assert.True(t, rec.Flushed)
		assert.False(t, rec.cleared)
	})
}

func TestInvocationResponseWriterCloseDuringFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &blockingFlushWriter{
			ResponseRecorder: httptest.NewRecorder(),
			deadline:         make(chan struct{}),
		}
		stream := &invocationResponseWriter{ResponseWriter: rec}
		require.NoError(t, stream.StartSSE(t.Context(), func(http.Header) {}, nil))
		go stream.Flush()
		synctest.Wait()

		// Closing the writer must unblock the in-flight flush and wait for it.
		before := time.Now()
		require.True(t, stream.close())
		assert.Equal(t, 10*time.Millisecond, time.Since(before))
		require.True(t, rec.cleared)
		require.True(t, rec.Flushed)
		rec.Flushed = false
		stream.Flush()
		assert.False(t, rec.Flushed)
	})
}

func TestPathHasPrefix(t *testing.T) {
	tests := []struct {
		name         string
		path         string
		prefixParts  []string
		want         int
		wantTrailing string
	}{
		{name: "match one prefix", path: "/v1.0/invoke/foo", prefixParts: []string{"v1.0"}, want: 6, wantTrailing: "invoke/foo"},
		{name: "match two prefixes", path: "/v1.0/invoke/foo", prefixParts: []string{"v1.0", "invoke"}, want: 13, wantTrailing: "foo"},
		{name: "ignore extra slashes", path: "//v1.0///invoke//foo", prefixParts: []string{"v1.0", "invoke"}, want: 17, wantTrailing: "foo"},
		{name: "extra slashes after match", path: "//v1.0///invoke//foo//bar", prefixParts: []string{"v1.0", "invoke"}, want: 17, wantTrailing: "foo//bar"},
		{name: "no slash at beginning", path: "v1.0//invoke//foo", prefixParts: []string{"v1.0", "invoke"}, want: 14, wantTrailing: "foo"},
		{name: "empty prefix", path: "/foo/bar", prefixParts: []string{}, want: 1, wantTrailing: "foo/bar"},
		{name: "empty path", path: "", prefixParts: []string{"v1.0", "invoke"}, want: -1},
		{name: "no match", path: "/foo/bar", prefixParts: []string{"v1.0", "invoke"}, want: -1},
		{name: "path is slash only", path: "/", prefixParts: []string{"v1.0", "invoke"}, want: -1},
		{name: "empty prefix skips multiple slashes", path: "///", prefixParts: []string{}, want: 3, wantTrailing: ""},
		{name: "missing initial part", path: "/foo/bar", prefixParts: []string{"bar"}, want: -1},
		{name: "match incomplete", path: "/v1.0", prefixParts: []string{"v1.0", "invoke"}, want: -1},
		{name: "trailing slash is required", path: "v1.0//invoke", prefixParts: []string{"v1.0", "invoke"}, want: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pathHasPrefix(tt.path, tt.prefixParts...)
			if got != tt.want {
				t.Errorf("pathHasPrefix() = %v, want %v", got, tt.want)
			} else if got >= 0 && tt.path[got:] != tt.wantTrailing {
				t.Errorf("trailing = %q, want %q", tt.path[got:], tt.wantTrailing)
			}
		})
	}
}

func TestFindTargetIDAndMethod(t *testing.T) {
	tests := []struct {
		name         string
		path         string
		headers      http.Header
		wantTargetID string
		wantMethod   string
	}{
		{name: "dapr-app-id header", path: "/foo/bar", headers: http.Header{"Dapr-App-Id": []string{"myapp"}}, wantTargetID: "myapp", wantMethod: "foo/bar"},
		{name: "basic auth", path: "/foo/bar", headers: http.Header{"Authorization": []string{"Basic ZGFwci1hcHAtaWQ6YXV0aA=="}}, wantTargetID: "auth", wantMethod: "foo/bar"},
		{name: "dapr-app-id header has priority over basic auth", path: "/foo/bar", headers: http.Header{"Dapr-App-Id": []string{"myapp"}, "Authorization": []string{"Basic ZGFwci1hcHAtaWQ6YXV0aA=="}}, wantTargetID: "myapp", wantMethod: "foo/bar"},
		{name: "path with internal target", path: "/v1.0/invoke/myapp/method/foo", wantTargetID: "myapp", wantMethod: "foo"},
		{name: "basic auth has priority over path", path: "/v1.0/invoke/myapp/method/foo", headers: http.Header{"Authorization": []string{"Basic ZGFwci1hcHAtaWQ6YXV0aA=="}}, wantTargetID: "auth", wantMethod: "v1.0/invoke/myapp/method/foo"},
		{name: "path with '/' method", path: "/v1.0/invoke/myapp/method/", wantTargetID: "myapp", wantMethod: ""},
		{name: "path with missing method", path: "/v1.0/invoke/myapp/method", wantTargetID: "", wantMethod: ""},
		{name: "path with http target unescaped", path: "/v1.0/invoke/http://example.com/method/foo", wantTargetID: "http://example.com", wantMethod: "foo"},
		{name: "path with https target unescaped", path: "/v1.0/invoke/https://example.com/method/foo", wantTargetID: "https://example.com", wantMethod: "foo"},
		{name: "path with http target escaped", path: "/v1.0/invoke/http%3A%2F%2Fexample.com/method/foo", wantTargetID: "http://example.com", wantMethod: "foo"},
		{name: "path with https target escaped", path: "/v1.0/invoke/https%3A%2F%2Fexample.com/method/foo", wantTargetID: "https://example.com", wantMethod: "foo"},
		{name: "path with https target partly escaped", path: "/v1.0/invoke/https%3A/%2Fexample.com/method/foo", wantTargetID: "https://example.com", wantMethod: "foo"},
		{name: "extra slashes are removed", path: "///foo//bar", headers: http.Header{"Dapr-App-Id": []string{"myapp"}}, wantTargetID: "myapp", wantMethod: "foo/bar"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotTargetID, gotMethod := findTargetIDAndMethod(tt.path, tt.headers)
			if gotTargetID != tt.wantTargetID {
				t.Errorf("findTargetIDAndMethod() gotTargetID = %v, want %v", gotTargetID, tt.wantTargetID)
			}
			if gotMethod != tt.wantMethod {
				t.Errorf("findTargetIDAndMethod() gotMethod = %v, want %v", gotMethod, tt.wantMethod)
			}
			appIDHeader := tt.headers.Get(consts.DaprAppIDHeader)
			if appIDHeader != "" {
				t.Error("dapr-app-id is present in request headers and shouldn't be")
			}
		})
	}
}

func getFakeDirectMessageResponse() *invokev1.InvokeMethodResponse {
	return getFakeDirectMessageResponseWithStatusCode(http.StatusOK)
}

func getFakeDirectMessageResponseWithStatusCode(code int) *invokev1.InvokeMethodResponse {
	// TODO: fix types
	//nolint:gosec
	return invokev1.NewInvokeMethodResponse(int32(code), http.StatusText(code), nil).
		WithRawDataString("fakeDirectMessageResponse").
		WithContentType("application/json")
}
