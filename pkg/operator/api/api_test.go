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

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apiextensionsV1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	commonapi "github.com/dapr/dapr/pkg/apis/common"
	componentsapi "github.com/dapr/dapr/pkg/apis/components/v1alpha1"
	configurationapi "github.com/dapr/dapr/pkg/apis/configuration/v1alpha1"
	httpendpointapi "github.com/dapr/dapr/pkg/apis/httpEndpoint/v1alpha1"
	mcpserverapi "github.com/dapr/dapr/pkg/apis/mcpserver/v1alpha1"
	resiliencyapi "github.com/dapr/dapr/pkg/apis/resiliency/v1alpha1"
	subscriptionsapiV2alpha1 "github.com/dapr/dapr/pkg/apis/subscriptions/v2alpha1"
	wfaclapi "github.com/dapr/dapr/pkg/apis/workflowaccesspolicy/v1alpha1"
	"github.com/dapr/dapr/pkg/client/clientset/versioned/scheme"
	"github.com/dapr/dapr/pkg/injector/annotations"
	injectorconsts "github.com/dapr/dapr/pkg/injector/consts"
	"github.com/dapr/dapr/pkg/operator/api/informer"
	informerfake "github.com/dapr/dapr/pkg/operator/api/informer/fake"
	operatorv1pb "github.com/dapr/dapr/pkg/proto/operator/v1"
	"github.com/dapr/kit/crypto/test"
)

type mockComponentUpdateServer struct {
	grpc.ServerStream
	Calls atomic.Int64
	Last  atomic.Pointer[operatorv1pb.ComponentUpdateEvent]
	ctx   context.Context
}

func (m *mockComponentUpdateServer) Send(e *operatorv1pb.ComponentUpdateEvent) error {
	m.Calls.Add(1)
	m.Last.Store(e)
	return nil
}

func (m *mockComponentUpdateServer) Context() context.Context {
	return m.ctx
}

type mockHTTPEndpointUpdateServer struct {
	grpc.ServerStream
	Calls atomic.Int64
	ctx   context.Context
}

func (m *mockHTTPEndpointUpdateServer) Send(*operatorv1pb.HTTPEndpointUpdateEvent) error {
	m.Calls.Add(1)
	return nil
}

func (m *mockHTTPEndpointUpdateServer) Context() context.Context {
	return m.ctx
}

type mockMCPServerUpdateServer struct {
	grpc.ServerStream
	Calls atomic.Int64
	ctx   context.Context
}

func (m *mockMCPServerUpdateServer) Send(*operatorv1pb.MCPServerUpdateEvent) error {
	m.Calls.Add(1)
	return nil
}

func (m *mockMCPServerUpdateServer) Context() context.Context {
	return m.ctx
}

func TestProcessComponentSecrets(t *testing.T) {
	t.Run("secret ref exists, not kubernetes secret store, no error", func(t *testing.T) {
		c := componentsapi.Component{
			Spec: componentsapi.ComponentSpec{
				Metadata: []commonapi.NameValuePair{
					{
						Name: "test1",
						SecretKeyRef: commonapi.SecretKeyRef{
							Name: "secret1",
							Key:  "key1",
						},
					},
				},
			},
			Auth: componentsapi.Auth{
				SecretStore: "secretstore",
			},
		}

		err := processComponentSecrets(t.Context(), &c, "default", nil)
		require.NoError(t, err)
	})

	t.Run("secret ref exists, kubernetes secret store, secret extracted", func(t *testing.T) {
		c := componentsapi.Component{
			Spec: componentsapi.ComponentSpec{
				Metadata: []commonapi.NameValuePair{
					{
						Name: "test1",
						SecretKeyRef: commonapi.SecretKeyRef{
							Name: "secret1",
							Key:  "key1",
						},
					},
				},
			},
			Auth: componentsapi.Auth{
				SecretStore: kubernetesSecretStore,
			},
		}

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secret1",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"key1": []byte("value1"),
				},
			}).
			Build()

		err = processComponentSecrets(t.Context(), &c, "default", client)
		require.NoError(t, err)

		enc := base64.StdEncoding.EncodeToString([]byte("value1"))
		jsonEnc, _ := json.Marshal(enc)

		assert.JSONEq(t, string(jsonEnc), string(c.Spec.Metadata[0].Value.Raw))
	})

	t.Run("secret ref exists, default kubernetes secret store, secret extracted", func(t *testing.T) {
		c := componentsapi.Component{
			Spec: componentsapi.ComponentSpec{
				Metadata: []commonapi.NameValuePair{
					{
						Name: "test1",
						SecretKeyRef: commonapi.SecretKeyRef{
							Name: "secret1",
							Key:  "key1",
						},
					},
				},
			},
			Auth: componentsapi.Auth{
				SecretStore: "",
			},
		}

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secret1",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"key1": []byte("value1"),
				},
			}).
			Build()

		err = processComponentSecrets(t.Context(), &c, "default", client)
		require.NoError(t, err)

		enc := base64.StdEncoding.EncodeToString([]byte("value1"))
		jsonEnc, _ := json.Marshal(enc)

		assert.JSONEq(t, string(jsonEnc), string(c.Spec.Metadata[0].Value.Raw))
	})
}

func TestProcessConfigurationSecrets(t *testing.T) {
	t.Run("no secret ref, no error", func(t *testing.T) {
		config := configurationapi.Configuration{
			Spec: configurationapi.ConfigurationSpec{
				TracingSpec: &configurationapi.TracingSpec{
					Otel: &configurationapi.OtelSpec{
						EndpointAddress: "otel.example.com:4317",
						Protocol:        "grpc",
						Headers: []commonapi.NameValuePair{
							{
								Name: "plain-header",
								Value: commonapi.DynamicValue{
									JSON: apiextensionsV1.JSON{Raw: []byte(`"plain-value"`)},
								},
							},
						},
					},
				},
			},
		}

		err := processConfigurationSecrets(t.Context(), &config, "default", nil)
		require.NoError(t, err)
		require.Len(t, config.Spec.TracingSpec.Otel.Headers, 1)
		assert.Equal(t, "plain-header", config.Spec.TracingSpec.Otel.Headers[0].Name)
		assert.Equal(t, "plain-value", config.Spec.TracingSpec.Otel.Headers[0].Value.String())
	})

	t.Run("secret ref exists, secret extracted", func(t *testing.T) {
		config := configurationapi.Configuration{
			Spec: configurationapi.ConfigurationSpec{
				TracingSpec: &configurationapi.TracingSpec{
					Otel: &configurationapi.OtelSpec{
						EndpointAddress: "otel.example.com:4317",
						Protocol:        "grpc",
						Headers: []commonapi.NameValuePair{
							{
								Name: "api-key",
								SecretKeyRef: commonapi.SecretKeyRef{
									Name: "otel-secret",
									Key:  "token",
								},
							},
						},
					},
				},
			},
		}

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "otel-secret",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"token": []byte("my-secret-api-key"),
				},
			}).
			Build()

		err = processConfigurationSecrets(t.Context(), &config, "default", client)
		require.NoError(t, err)
		require.Len(t, config.Spec.TracingSpec.Otel.Headers, 1)
		assert.Equal(t, "api-key", config.Spec.TracingSpec.Otel.Headers[0].Name)
		assert.Equal(t, "my-secret-api-key", config.Spec.TracingSpec.Otel.Headers[0].Value.String())
	})

	t.Run("secret ref with missing secret returns error", func(t *testing.T) {
		config := configurationapi.Configuration{
			Spec: configurationapi.ConfigurationSpec{
				TracingSpec: &configurationapi.TracingSpec{
					Otel: &configurationapi.OtelSpec{
						EndpointAddress: "otel.example.com:4317",
						Protocol:        "grpc",
						Headers: []commonapi.NameValuePair{
							{
								Name: "api-key",
								SecretKeyRef: commonapi.SecretKeyRef{
									Name: "nonexistent-secret",
									Key:  "token",
								},
							},
						},
					},
				},
			},
		}

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).
			Build()

		err = processConfigurationSecrets(t.Context(), &config, "default", client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get secret")
	})

	t.Run("secret ref with missing key returns error", func(t *testing.T) {
		config := configurationapi.Configuration{
			Spec: configurationapi.ConfigurationSpec{
				TracingSpec: &configurationapi.TracingSpec{
					Otel: &configurationapi.OtelSpec{
						EndpointAddress: "otel.example.com:4317",
						Protocol:        "grpc",
						Headers: []commonapi.NameValuePair{
							{
								Name: "api-key",
								SecretKeyRef: commonapi.SecretKeyRef{
									Name: "otel-secret",
									Key:  "nonexistent-key",
								},
							},
						},
					},
				},
			},
		}

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "otel-secret",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"token": []byte("my-secret-value"),
				},
			}).
			Build()

		err = processConfigurationSecrets(t.Context(), &config, "default", client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "key nonexistent-key not found in secret")
	})

	t.Run("multiple headers with mix of plaintext and secrets", func(t *testing.T) {
		config := configurationapi.Configuration{
			Spec: configurationapi.ConfigurationSpec{
				TracingSpec: &configurationapi.TracingSpec{
					Otel: &configurationapi.OtelSpec{
						EndpointAddress: "otel.example.com:4317",
						Protocol:        "grpc",
						Headers: []commonapi.NameValuePair{
							{
								Name: "plain-header",
								Value: commonapi.DynamicValue{
									JSON: apiextensionsV1.JSON{Raw: []byte(`"plain-value"`)},
								},
							},
							{
								Name: "secret-header",
								SecretKeyRef: commonapi.SecretKeyRef{
									Name: "otel-secret",
									Key:  "token",
								},
							},
						},
					},
				},
			},
		}

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "otel-secret",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"token": []byte("resolved-secret"),
				},
			}).
			Build()

		err = processConfigurationSecrets(t.Context(), &config, "default", client)
		require.NoError(t, err)
		require.Len(t, config.Spec.TracingSpec.Otel.Headers, 2)
		assert.Equal(t, "plain-header", config.Spec.TracingSpec.Otel.Headers[0].Name)
		assert.Equal(t, "plain-value", config.Spec.TracingSpec.Otel.Headers[0].Value.String())
		assert.Equal(t, "secret-header", config.Spec.TracingSpec.Otel.Headers[1].Name)
		assert.Equal(t, "resolved-secret", config.Spec.TracingSpec.Otel.Headers[1].Value.String())
	})

	t.Run("empty key returns error", func(t *testing.T) {
		config := configurationapi.Configuration{
			Spec: configurationapi.ConfigurationSpec{
				TracingSpec: &configurationapi.TracingSpec{
					Otel: &configurationapi.OtelSpec{
						EndpointAddress: "otel.example.com:4317",
						Protocol:        "grpc",
						Headers: []commonapi.NameValuePair{
							{
								Name: "api-key",
								SecretKeyRef: commonapi.SecretKeyRef{
									Name: "otel-secret",
									Key:  "",
								},
							},
						},
					},
				},
			},
		}

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "otel-secret",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"token": []byte("my-secret-value"),
				},
			}).
			Build()

		err = processConfigurationSecrets(t.Context(), &config, "default", client)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "secret key is required")
	})
}

func TestComponentUpdate(t *testing.T) {
	appID := spiffeid.RequireFromString("spiffe://example.org/ns/ns1/app1")
	serverID := spiffeid.RequireFromString("spiffe://example.org/ns/dapr-system/dapr-operator")
	pki := test.GenPKI(t, test.PKIOptions{
		LeafID:   serverID,
		ClientID: appID,
	})

	t.Run("expect error if requesting for different namespace", func(t *testing.T) {
		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).Build()

		mockSidecar := &mockComponentUpdateServer{ctx: pki.ClientGRPCCtx(t)}
		api := NewAPIServer(Options{Client: client}).(*apiServer)

		// Start sidecar update loop
		err = api.ComponentUpdate(&operatorv1pb.ComponentUpdateRequest{
			Namespace: "ns2",
		}, mockSidecar)
		require.Error(t, err)
		status, ok := status.FromError(err)
		require.True(t, ok)
		assert.Equal(t, codes.PermissionDenied, status.Code())

		assert.Equal(t, int64(0), mockSidecar.Calls.Load())
	})

	t.Run("skip sidecar update if namespace doesn't match", func(t *testing.T) {
		c := componentsapi.Component{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns2",
			},
			Spec: componentsapi.ComponentSpec{},
		}

		fakeInformer := informerfake.New[componentsapi.Component]().
			WithWatchUpdates(func(context.Context, string) (<-chan *informer.Event[componentsapi.Component], context.CancelFunc, error) {
				ch := make(chan *informer.Event[componentsapi.Component])
				go func() {
					ch <- &informer.Event[componentsapi.Component]{
						Manifest: c,
						Type:     operatorv1pb.ResourceEventType_CREATED,
					}
					close(ch)
				}()
				return ch, func() {}, nil
			})

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).Build()

		mockSidecar := &mockComponentUpdateServer{ctx: pki.ClientGRPCCtx(t)}
		api := NewAPIServer(Options{Client: client}).(*apiServer)
		api.compInformer = fakeInformer

		// Start sidecar update loop
		require.NoError(t, api.ComponentUpdate(&operatorv1pb.ComponentUpdateRequest{
			Namespace: "ns1",
		}, mockSidecar))

		assert.Equal(t, int64(0), mockSidecar.Calls.Load())
	})

	t.Run("sidecar is updated when component namespace is a match", func(t *testing.T) {
		c := componentsapi.Component{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns1",
			},
			Spec: componentsapi.ComponentSpec{},
		}

		fakeInformer := informerfake.New[componentsapi.Component]().
			WithWatchUpdates(func(context.Context, string) (<-chan *informer.Event[componentsapi.Component], context.CancelFunc, error) {
				ch := make(chan *informer.Event[componentsapi.Component])
				go func() {
					ch <- &informer.Event[componentsapi.Component]{
						Manifest: c,
						Type:     operatorv1pb.ResourceEventType_CREATED,
					}
					close(ch)
				}()
				return ch, func() {}, nil
			})

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).Build()

		mockSidecar := &mockComponentUpdateServer{ctx: pki.ClientGRPCCtx(t)}
		api := NewAPIServer(Options{Client: client}).(*apiServer)
		api.compInformer = fakeInformer

		// Start sidecar update loop
		api.ComponentUpdate(&operatorv1pb.ComponentUpdateRequest{
			Namespace: "ns1",
		}, mockSidecar)

		assert.Equal(t, int64(1), mockSidecar.Calls.Load())
	})

	t.Run("secrets are resolved into a copy and not for DELETED events", func(t *testing.T) {
		c := componentsapi.Component{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "comp1",
				Namespace: "ns1",
			},
			Spec: componentsapi.ComponentSpec{
				Metadata: []commonapi.NameValuePair{
					{
						Name: "test1",
						SecretKeyRef: commonapi.SecretKeyRef{
							Name: "secret1",
							Key:  "key1",
						},
					},
				},
			},
		}

		s := runtime.NewScheme()
		require.NoError(t, scheme.AddToScheme(s))
		require.NoError(t, corev1.AddToScheme(s))

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secret1",
					Namespace: "ns1",
				},
				Data: map[string][]byte{
					"key1": []byte("value1"),
				},
			}).
			Build()

		for _, eventType := range []operatorv1pb.ResourceEventType{
			operatorv1pb.ResourceEventType_CREATED,
			operatorv1pb.ResourceEventType_UPDATED,
			operatorv1pb.ResourceEventType_DELETED,
		} {
			fakeInformer := informerfake.New[componentsapi.Component]().
				WithWatchUpdates(func(context.Context, string) (<-chan *informer.Event[componentsapi.Component], context.CancelFunc, error) {
					ch := make(chan *informer.Event[componentsapi.Component])
					go func() {
						ch <- &informer.Event[componentsapi.Component]{
							Manifest: c,
							Type:     eventType,
						}
						close(ch)
					}()
					return ch, func() {}, nil
				})

			mockSidecar := &mockComponentUpdateServer{ctx: pki.ClientGRPCCtx(t)}
			api := NewAPIServer(Options{Client: client}).(*apiServer)
			api.compInformer = fakeInformer

			api.ComponentUpdate(&operatorv1pb.ComponentUpdateRequest{
				Namespace: "ns1",
			}, mockSidecar)

			require.Equal(t, int64(1), mockSidecar.Calls.Load())
			ev := mockSidecar.Last.Load()
			assert.Equal(t, eventType, ev.GetType())

			var got componentsapi.Component
			require.NoError(t, json.Unmarshal(ev.GetComponent(), &got))
			assert.Equal(t, "comp1", got.Name)
			require.Len(t, got.Spec.Metadata, 1)
			if eventType == operatorv1pb.ResourceEventType_DELETED {
				assert.Empty(t, got.Spec.Metadata[0].Value.Raw, "secrets must not be resolved for DELETED events")
			} else {
				assert.JSONEq(t, `"`+base64.StdEncoding.EncodeToString([]byte("value1"))+`"`, string(got.Spec.Metadata[0].Value.Raw))
			}

			// The manifest handed to the loop must not be mutated by secret resolution.
			assert.Empty(t, c.Spec.Metadata[0].Value.Raw, "manifest shared with the informer cache was mutated")
		}
	})
}

func TestHTTPEndpointUpdate(t *testing.T) {
	appID := spiffeid.RequireFromString("spiffe://example.org/ns/ns1/app1")
	serverID := spiffeid.RequireFromString("spiffe://example.org/ns/dapr-system/dapr-operator")
	pki := test.GenPKI(t, test.PKIOptions{
		LeafID:   serverID,
		ClientID: appID,
	})

	s := runtime.NewScheme()
	err := scheme.AddToScheme(s)
	require.NoError(t, err)

	err = corev1.AddToScheme(s)
	require.NoError(t, err)

	client := fake.NewClientBuilder().
		WithScheme(s).Build()

	t.Run("expect error if requesting for different namespace", func(t *testing.T) {
		mockSidecar := &mockHTTPEndpointUpdateServer{ctx: pki.ClientGRPCCtx(t)}
		api := NewAPIServer(Options{Client: client}).(*apiServer)

		// Start sidecar update loop
		err := api.HTTPEndpointUpdate(&operatorv1pb.HTTPEndpointUpdateRequest{
			Namespace: "ns2",
		}, mockSidecar)

		require.Error(t, err)
		status, ok := status.FromError(err)
		require.True(t, ok)
		assert.Equal(t, codes.PermissionDenied, status.Code())

		assert.Equal(t, int64(0), mockSidecar.Calls.Load())
	})

	t.Run("skip sidecar update if namespace doesn't match", func(t *testing.T) {
		e := httpendpointapi.HTTPEndpoint{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns2",
			},
			Spec: httpendpointapi.HTTPEndpointSpec{},
		}

		fakeInformer := informerfake.New[httpendpointapi.HTTPEndpoint]().
			WithWatchUpdates(func(context.Context, string) (<-chan *informer.Event[httpendpointapi.HTTPEndpoint], context.CancelFunc, error) {
				ch := make(chan *informer.Event[httpendpointapi.HTTPEndpoint])
				go func() {
					ch <- &informer.Event[httpendpointapi.HTTPEndpoint]{
						Manifest: e,
						Type:     operatorv1pb.ResourceEventType_CREATED,
					}
					close(ch)
				}()
				return ch, func() {}, nil
			})

		mockSidecar := &mockHTTPEndpointUpdateServer{ctx: pki.ClientGRPCCtx(t)}
		api := NewAPIServer(Options{Client: client}).(*apiServer)
		api.endpointInformer = fakeInformer

		// Start sidecar update loop
		require.NoError(t, api.HTTPEndpointUpdate(&operatorv1pb.HTTPEndpointUpdateRequest{
			Namespace: "ns1",
		}, mockSidecar))

		assert.Equal(t, int64(0), mockSidecar.Calls.Load())
	})

	t.Run("sidecar is updated when endpoint namespace is a match", func(t *testing.T) {
		e := httpendpointapi.HTTPEndpoint{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns1",
			},
			Spec: httpendpointapi.HTTPEndpointSpec{},
		}

		fakeInformer := informerfake.New[httpendpointapi.HTTPEndpoint]().
			WithWatchUpdates(func(context.Context, string) (<-chan *informer.Event[httpendpointapi.HTTPEndpoint], context.CancelFunc, error) {
				ch := make(chan *informer.Event[httpendpointapi.HTTPEndpoint])
				go func() {
					ch <- &informer.Event[httpendpointapi.HTTPEndpoint]{
						Manifest: e,
						Type:     operatorv1pb.ResourceEventType_CREATED,
					}
					close(ch)
				}()
				return ch, func() {}, nil
			})

		mockSidecar := &mockHTTPEndpointUpdateServer{ctx: pki.ClientGRPCCtx(t)}
		api := NewAPIServer(Options{Client: client}).(*apiServer)
		api.endpointInformer = fakeInformer

		// Start sidecar update loop
		require.NoError(t, api.HTTPEndpointUpdate(&operatorv1pb.HTTPEndpointUpdateRequest{
			Namespace: "ns1",
		}, mockSidecar))

		assert.Equal(t, int64(1), mockSidecar.Calls.Load())
	})
}

func TestListScopes(t *testing.T) {
	appID := spiffeid.RequireFromString("spiffe://example.org/ns/namespace-a/app1")
	serverID := spiffeid.RequireFromString("spiffe://example.org/ns/dapr-system/dapr-operator")
	pki := test.GenPKI(t, test.PKIOptions{
		LeafID:   serverID,
		ClientID: appID,
	})

	t.Run("list components scoping", func(t *testing.T) {
		av, kind := componentsapi.SchemeGroupVersion.WithKind("Component").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{
			Kind:       kind,
			APIVersion: av,
		}
		comp1 := &componentsapi.Component{
			TypeMeta: typeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:      "obj1",
				Namespace: "namespace-a",
			},
		}
		comp2 := &componentsapi.Component{
			TypeMeta: typeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:      "obj2",
				Namespace: "namespace-a",
			},
			Scoped: commonapi.Scoped{Scopes: []string{"app1", "app2"}},
		}
		comp3 := &componentsapi.Component{
			TypeMeta: typeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:      "obj3",
				Namespace: "namespace-a",
			},
			Scoped: commonapi.Scoped{Scopes: []string{"notapp1", "app2"}},
		}

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = componentsapi.AddToScheme(s)
		require.NoError(t, err)

		cl := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(comp1, comp2, comp3).
			Build()

		api := NewAPIServer(Options{Client: cl}).(*apiServer)

		res, err := api.ListComponents(pki.ClientGRPCCtx(t), &operatorv1pb.ListComponentsRequest{
			Namespace: "namespace-a",
		})
		require.NoError(t, err)
		require.Len(t, res.GetComponents(), 2)
		exp := make([][]byte, 0, 2)
		var b []byte
		b, err = json.Marshal(comp1)
		require.NoError(t, err)
		exp = append(exp, b)
		b, err = json.Marshal(comp2)
		require.NoError(t, err)
		exp = append(exp, b)

		assert.ElementsMatch(t, exp, res.GetComponents())
	})

	t.Run("list http endpoints scoping", func(t *testing.T) {
		av, kind := httpendpointapi.SchemeGroupVersion.WithKind("HTTPEndpoint").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{
			Kind:       kind,
			APIVersion: av,
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "app2-token",
				Namespace: "namespace-a",
			},
			Data: map[string][]byte{"token": []byte("app2-only")},
		}
		ep1 := &httpendpointapi.HTTPEndpoint{
			TypeMeta: typeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:      "obj1",
				Namespace: "namespace-a",
			},
		}
		ep2 := &httpendpointapi.HTTPEndpoint{
			TypeMeta: typeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:      "obj2",
				Namespace: "namespace-a",
			},
			Scoped: commonapi.Scoped{Scopes: []string{"app1", "app2"}},
		}
		ep3 := &httpendpointapi.HTTPEndpoint{
			TypeMeta: typeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:      "obj3",
				Namespace: "namespace-a",
			},
			Spec: httpendpointapi.HTTPEndpointSpec{
				Headers: []commonapi.NameValuePair{{
					Name: "Authorization",
					SecretKeyRef: commonapi.SecretKeyRef{
						Name: "app2-token",
						Key:  "token",
					},
				}},
			},
			Scoped: commonapi.Scoped{Scopes: []string{"notapp1", "app2"}},
		}

		s := runtime.NewScheme()
		require.NoError(t, scheme.AddToScheme(s))
		require.NoError(t, corev1.AddToScheme(s))
		require.NoError(t, httpendpointapi.AddToScheme(s))

		cl := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(secret, ep1, ep2, ep3).
			Build()

		api := NewAPIServer(Options{Client: cl}).(*apiServer)

		res, err := api.ListHTTPEndpoints(pki.ClientGRPCCtx(t), &operatorv1pb.ListHTTPEndpointsRequest{
			Namespace: "namespace-a",
		})
		require.NoError(t, err)

		names := make([]string, 0, len(res.GetHttpEndpoints()))
		for _, b := range res.GetHttpEndpoints() {
			var endpoint httpendpointapi.HTTPEndpoint
			require.NoError(t, json.Unmarshal(b, &endpoint))
			names = append(names, endpoint.Name)
			assert.NotContains(t, string(b), base64.StdEncoding.EncodeToString([]byte("app2-only")))
		}
		assert.ElementsMatch(t, []string{"obj1", "obj2"}, names)
	})

	t.Run("list mcp servers scoping", func(t *testing.T) {
		av, kind := mcpserverapi.SchemeGroupVersion.WithKind("MCPServer").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{
			Kind:       kind,
			APIVersion: av,
		}
		endpoint := mcpserverapi.MCPEndpoint{
			StreamableHTTP: &mcpserverapi.MCPStreamableHTTP{URL: "https://mcp.example.com/mcp/"},
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "app2-token",
				Namespace: "namespace-a",
			},
			Data: map[string][]byte{"token": []byte("app2-only")},
		}
		srv1 := &mcpserverapi.MCPServer{
			TypeMeta: typeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:      "obj1",
				Namespace: "namespace-a",
			},
			Spec: mcpserverapi.MCPServerSpec{Endpoint: endpoint},
		}
		srv2 := &mcpserverapi.MCPServer{
			TypeMeta: typeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:      "obj2",
				Namespace: "namespace-a",
			},
			Spec:   mcpserverapi.MCPServerSpec{Endpoint: endpoint},
			Scoped: commonapi.Scoped{Scopes: []string{"app1", "app2"}},
		}
		srv3 := &mcpserverapi.MCPServer{
			TypeMeta: typeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Name:      "obj3",
				Namespace: "namespace-a",
			},
			Spec: mcpserverapi.MCPServerSpec{
				Endpoint: mcpserverapi.MCPEndpoint{
					StreamableHTTP: &mcpserverapi.MCPStreamableHTTP{
						URL: "https://mcp.example.com/mcp/",
						Headers: []commonapi.NameValuePair{{
							Name: "Authorization",
							SecretKeyRef: commonapi.SecretKeyRef{
								Name: "app2-token",
								Key:  "token",
							},
						}},
					},
				},
			},
			Scoped: commonapi.Scoped{Scopes: []string{"notapp1", "app2"}},
		}

		s := runtime.NewScheme()
		require.NoError(t, scheme.AddToScheme(s))
		require.NoError(t, corev1.AddToScheme(s))
		require.NoError(t, mcpserverapi.AddToScheme(s))

		cl := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(secret, srv1, srv2, srv3).
			Build()

		api := NewAPIServer(Options{Client: cl}).(*apiServer)

		res, err := api.ListMCPServers(pki.ClientGRPCCtx(t), &operatorv1pb.ListMCPServersRequest{
			Namespace: "namespace-a",
		})
		require.NoError(t, err)

		names := make([]string, 0, len(res.GetMcpServers()))
		for _, b := range res.GetMcpServers() {
			var srv mcpserverapi.MCPServer
			require.NoError(t, json.Unmarshal(b, &srv))
			names = append(names, srv.Name)
			assert.NotContains(t, string(b), base64.StdEncoding.EncodeToString([]byte("app2-only")))
		}
		assert.ElementsMatch(t, []string{"obj1", "obj2"}, names)
	})

	scopedObjectMeta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "namespace-a"}
	}
	newScheme := func(t *testing.T, addToScheme func(*runtime.Scheme) error) *runtime.Scheme {
		t.Helper()
		s := runtime.NewScheme()
		require.NoError(t, scheme.AddToScheme(s))
		require.NoError(t, addToScheme(s))
		return s
	}

	t.Run("list subscriptions scoping", func(t *testing.T) {
		av, kind := subscriptionsapiV2alpha1.SchemeGroupVersion.WithKind("Subscription").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{Kind: kind, APIVersion: av}
		cl := fake.NewClientBuilder().
			WithScheme(newScheme(t, subscriptionsapiV2alpha1.AddToScheme)).
			WithObjects(
				&subscriptionsapiV2alpha1.Subscription{TypeMeta: typeMeta, ObjectMeta: scopedObjectMeta("obj1")},
				&subscriptionsapiV2alpha1.Subscription{TypeMeta: typeMeta, ObjectMeta: scopedObjectMeta("obj2"), Scopes: []string{"app1", "app2"}},
				&subscriptionsapiV2alpha1.Subscription{TypeMeta: typeMeta, ObjectMeta: scopedObjectMeta("obj3"), Scopes: []string{"notapp1", "app2"}},
			).
			Build()

		api := NewAPIServer(Options{Client: cl}).(*apiServer)
		res, err := api.ListSubscriptionsV2(pki.ClientGRPCCtx(t), &operatorv1pb.ListSubscriptionsRequest{
			Namespace: "namespace-a",
		})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"obj1", "obj2"}, resourceNames(t, res.GetSubscriptions()))
	})

	t.Run("list and get resiliencies scoping", func(t *testing.T) {
		av, kind := resiliencyapi.SchemeGroupVersion.WithKind("Resiliency").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{Kind: kind, APIVersion: av}
		cl := fake.NewClientBuilder().
			WithScheme(newScheme(t, resiliencyapi.AddToScheme)).
			WithObjects(
				&resiliencyapi.Resiliency{TypeMeta: typeMeta, ObjectMeta: scopedObjectMeta("obj1")},
				&resiliencyapi.Resiliency{TypeMeta: typeMeta, ObjectMeta: scopedObjectMeta("obj2"), Scopes: []string{"app1", "app2"}},
				&resiliencyapi.Resiliency{TypeMeta: typeMeta, ObjectMeta: scopedObjectMeta("obj3"), Scopes: []string{"notapp1", "app2"}},
			).
			Build()

		api := NewAPIServer(Options{Client: cl}).(*apiServer)
		res, err := api.ListResiliency(pki.ClientGRPCCtx(t), &operatorv1pb.ListResiliencyRequest{
			Namespace: "namespace-a",
		})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"obj1", "obj2"}, resourceNames(t, res.GetResiliencies()))

		for _, name := range []string{"obj1", "obj2"} {
			_, err = api.GetResiliency(pki.ClientGRPCCtx(t), &operatorv1pb.GetResiliencyRequest{Name: name, Namespace: "namespace-a"})
			require.NoError(t, err, name)
		}
		_, err = api.GetResiliency(pki.ClientGRPCCtx(t), &operatorv1pb.GetResiliencyRequest{Name: "obj3", Namespace: "namespace-a"})
		assert.Equal(t, codes.NotFound, status.Code(err))
		_, errMissing := api.GetResiliency(pki.ClientGRPCCtx(t), &operatorv1pb.GetResiliencyRequest{Name: "obj4", Namespace: "namespace-a"})
		assert.Equal(t, codes.NotFound, status.Code(errMissing))
		assert.Equal(t, strings.ReplaceAll(errMissing.Error(), "obj4", "obj3"), err.Error())
	})

	t.Run("list workflow access policies scoping", func(t *testing.T) {
		av, kind := wfaclapi.SchemeGroupVersion.WithKind("WorkflowAccessPolicy").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{Kind: kind, APIVersion: av}
		cl := fake.NewClientBuilder().
			WithScheme(newScheme(t, wfaclapi.AddToScheme)).
			WithObjects(
				&wfaclapi.WorkflowAccessPolicy{TypeMeta: typeMeta, ObjectMeta: scopedObjectMeta("obj1")},
				&wfaclapi.WorkflowAccessPolicy{TypeMeta: typeMeta, ObjectMeta: scopedObjectMeta("obj2"), Scoped: commonapi.Scoped{Scopes: []string{"app1", "app2"}}},
				&wfaclapi.WorkflowAccessPolicy{TypeMeta: typeMeta, ObjectMeta: scopedObjectMeta("obj3"), Scoped: commonapi.Scoped{Scopes: []string{"notapp1", "app2"}}},
			).
			Build()

		api := NewAPIServer(Options{Client: cl}).(*apiServer)
		res, err := api.ListWorkflowAccessPolicy(pki.ClientGRPCCtx(t), &operatorv1pb.ListWorkflowAccessPolicyRequest{
			Namespace: "namespace-a",
		})
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"obj1", "obj2"}, resourceNames(t, res.GetPolicies()))
	})
}

func TestGetConfigurationAssignment(t *testing.T) {
	appID := spiffeid.RequireFromString("spiffe://example.org/ns/namespace-a/app1")
	serverID := spiffeid.RequireFromString("spiffe://example.org/ns/dapr-system/dapr-operator")
	pki := test.GenPKI(t, test.PKIOptions{
		LeafID:   serverID,
		ClientID: appID,
	})

	s := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(s))
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, configurationapi.AddToScheme(s))

	av, kind := configurationapi.SchemeGroupVersion.WithKind("Configuration").ToAPIVersionAndKind()
	typeMeta := metav1.TypeMeta{Kind: kind, APIVersion: av}
	configs := []client.Object{
		&configurationapi.Configuration{TypeMeta: typeMeta, ObjectMeta: metav1.ObjectMeta{Name: "cfg1", Namespace: "namespace-a"}},
		&configurationapi.Configuration{TypeMeta: typeMeta, ObjectMeta: metav1.ObjectMeta{Name: "cfg2", Namespace: "namespace-a"}},
		&configurationapi.Configuration{TypeMeta: typeMeta, ObjectMeta: metav1.ObjectMeta{Name: "cfg3", Namespace: "namespace-a"}},
	}
	daprPod := func(name, app, config string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "namespace-a",
			Labels:    map[string]string{injectorconsts.SidecarAppIDLabel: app},
			Annotations: map[string]string{
				annotations.KeyEnabled: "true",
				annotations.KeyAppID:   app,
				annotations.KeyConfig:  config,
			},
		}}
	}

	// newAPIReader returns a fake API reader serving the given pods. Like the API
	// server, and unlike the fake client, it honours status.phase field selectors.
	newAPIReader := func(pods ...client.Object) client.Reader {
		return fake.NewClientBuilder().WithScheme(s).WithObjects(pods...).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				lo := (&client.ListOptions{}).ApplyOptions(opts)
				selector := lo.FieldSelector
				lo.FieldSelector = nil
				if err := c.List(ctx, list, lo); err != nil || selector == nil {
					return err
				}
				items, err := meta.ExtractList(list)
				if err != nil {
					return err
				}
				var kept []runtime.Object
				for _, item := range items {
					var pod corev1.Pod
					if err := c.Get(ctx, client.ObjectKeyFromObject(item.(client.Object)), &pod); err != nil {
						return err
					}
					if selector.Matches(fields.Set{"status.phase": string(pod.Status.Phase)}) {
						kept = append(kept, item)
					}
				}
				return meta.SetList(list, kept)
			},
		}).Build()
	}

	get := func(t *testing.T, api *apiServer, name string) error {
		t.Helper()
		_, err := api.GetConfiguration(pki.ClientGRPCCtx(t), &operatorv1pb.GetConfigurationRequest{
			Name:      name,
			Namespace: "namespace-a",
		})
		return err
	}

	t.Run("only configurations assigned to the app's pods are returned", func(t *testing.T) {
		// Mid rollout: old and new pods of app1 carry different configurations.
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(configs...).WithObjects(
			daprPod("app1-old", "app1", "cfg1"),
			daprPod("app1-new", "app1", "cfg2"),
			daprPod("app2", "app2", "cfg3"),
		).Build()
		api := NewAPIServer(Options{Client: cl}).(*apiServer)

		require.NoError(t, get(t, api, "cfg1"))
		require.NoError(t, get(t, api, "cfg2"))
		assert.Equal(t, codes.PermissionDenied, status.Code(get(t, api, "cfg3")))
	})

	t.Run("comma separated annotation resolves to the first configuration, as daprd loads", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(configs...).WithObjects(
			daprPod("app1", "app1", "cfg1,cfg2"),
		).Build()
		api := NewAPIServer(Options{Client: cl}).(*apiServer)

		require.NoError(t, get(t, api, "cfg1"))
		assert.Equal(t, codes.PermissionDenied, status.Code(get(t, api, "cfg2")))
		assert.Equal(t, codes.PermissionDenied, status.Code(get(t, api, "cfg1,cfg2")))
	})

	t.Run("a cached pod is trusted without reading the API server", func(t *testing.T) {
		cached := fake.NewClientBuilder().WithScheme(s).WithObjects(configs...).WithObjects(daprPod("app1", "app1", "")).Build()
		apiReader := newAPIReader(daprPod("app1", "app1", "cfg1"))
		api := NewAPIServer(Options{Client: cached, PodAPIReader: apiReader}).(*apiServer)

		assert.Equal(t, codes.PermissionDenied, status.Code(get(t, api, "cfg1")))
		assigned, err := api.appAssignedConfiguration(t.Context(), "namespace-a", "app1")
		require.NoError(t, err)
		assert.Empty(t, assigned)
	})

	t.Run("cache errors fall back to the API reader", func(t *testing.T) {
		cached := fake.NewClientBuilder().WithScheme(s).WithObjects(configs...).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("cache not started")
			},
		}).Build()
		apiReader := newAPIReader(daprPod("app1", "app1", "cfg1"))
		api := NewAPIServer(Options{Client: cached, PodAPIReader: apiReader}).(*apiServer)

		require.NoError(t, get(t, api, "cfg1"))
	})

	t.Run("configuration updates fall back to the API reader when the pod is not cached", func(t *testing.T) {
		cached := fake.NewClientBuilder().WithScheme(s).Build()
		apiReader := newAPIReader(daprPod("app1", "app1", "cfg1"))
		api := NewAPIServer(Options{Client: cached, PodAPIReader: apiReader}).(*apiServer)

		assigned, err := api.appAssignedConfiguration(t.Context(), "namespace-a", "app1")
		require.NoError(t, err)
		assert.Equal(t, "cfg1", assigned)
	})

	t.Run("app without a pod is denied", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(s).WithObjects(configs...).Build()
		api := NewAPIServer(Options{Client: cl}).(*apiServer)
		assert.Equal(t, codes.PermissionDenied, status.Code(get(t, api, "cfg1")))
	})

	t.Run("falls back to the API reader when the pod is not cached yet", func(t *testing.T) {
		cached := fake.NewClientBuilder().WithScheme(s).WithObjects(configs...).Build()
		apiReader := newAPIReader(daprPod("app1", "app1", "cfg1"))
		api := NewAPIServer(Options{Client: cached, PodAPIReader: apiReader}).(*apiServer)

		require.NoError(t, get(t, api, "cfg1"))
		assert.Equal(t, codes.PermissionDenied, status.Code(get(t, api, "cfg2")))
	})

	t.Run("terminated pods do not keep a configuration assigned", func(t *testing.T) {
		evicted := daprPod("app1-evicted", "app1", "cfg1")
		evicted.Status.Phase = corev1.PodFailed
		completed := daprPod("app1-completed", "app1", "cfg3")
		completed.Status.Phase = corev1.PodSucceeded
		running := daprPod("app1-running", "app1", "cfg2")
		running.Status.Phase = corev1.PodRunning
		cached := fake.NewClientBuilder().WithScheme(s).WithObjects(configs...).Build()
		apiReader := newAPIReader(evicted, completed, running)
		api := NewAPIServer(Options{Client: cached, PodAPIReader: apiReader}).(*apiServer)

		require.NoError(t, get(t, api, "cfg2"))
		assert.Equal(t, codes.PermissionDenied, status.Code(get(t, api, "cfg1")))
		assert.Equal(t, codes.PermissionDenied, status.Code(get(t, api, "cfg3")))
		assigned, err := api.appAssignedConfiguration(t.Context(), "namespace-a", "app1")
		require.NoError(t, err)
		assert.Equal(t, "cfg2", assigned)
	})
}

func resourceNames(t *testing.T, items [][]byte) []string {
	t.Helper()
	names := make([]string, 0, len(items))
	for _, b := range items {
		var obj metav1.PartialObjectMetadata
		require.NoError(t, json.Unmarshal(b, &obj))
		names = append(names, obj.Name)
	}
	return names
}

func TestListsNamespaced(t *testing.T) {
	appID := spiffeid.RequireFromString("spiffe://example.org/ns/namespace-a/app1")
	serverID := spiffeid.RequireFromString("spiffe://example.org/ns/dapr-system/dapr-operator")
	pki := test.GenPKI(t, test.PKIOptions{
		LeafID:   serverID,
		ClientID: appID,
	})

	t.Run("list components namespace scoping", func(t *testing.T) {
		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = componentsapi.AddToScheme(s)
		require.NoError(t, err)

		av, kind := componentsapi.SchemeGroupVersion.WithKind("Component").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{
			Kind:       kind,
			APIVersion: av,
		}
		cl := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&componentsapi.Component{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "obj1",
					Namespace: "namespace-a",
				},
			}, &componentsapi.Component{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "obj2",
					Namespace: "namespace-b",
				},
			}).
			Build()

		api := NewAPIServer(Options{Client: cl}).(*apiServer)

		res, err := api.ListComponents(pki.ClientGRPCCtx(t), &operatorv1pb.ListComponentsRequest{
			Namespace: "namespace-a",
		})
		require.NoError(t, err)
		assert.Len(t, res.GetComponents(), 1)

		var sub resiliencyapi.Resiliency
		require.NoError(t, yaml.Unmarshal(res.GetComponents()[0], &sub))

		assert.Equal(t, "obj1", sub.Name)
		assert.Equal(t, "namespace-a", sub.Namespace)

		res, err = api.ListComponents(pki.ClientGRPCCtx(t), &operatorv1pb.ListComponentsRequest{
			Namespace: "namespace-c",
		})
		require.Error(t, err)
		assert.Empty(t, res.GetComponents())
	})

	t.Run("list subscriptions namespace scoping", func(t *testing.T) {
		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = subscriptionsapiV2alpha1.AddToScheme(s)
		require.NoError(t, err)

		av, kind := subscriptionsapiV2alpha1.SchemeGroupVersion.WithKind("Subscription").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{
			Kind:       kind,
			APIVersion: av,
		}
		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&subscriptionsapiV2alpha1.Subscription{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sub1",
					Namespace: "namespace-a",
				},
			}, &subscriptionsapiV2alpha1.Subscription{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "sub2",
					Namespace: "namespace-b",
				},
			}).
			Build()

		api := NewAPIServer(Options{Client: client}).(*apiServer)

		res, err := api.ListSubscriptionsV2(pki.ClientGRPCCtx(t), &operatorv1pb.ListSubscriptionsRequest{
			Namespace: "namespace-a",
		})

		require.NoError(t, err)
		assert.Len(t, res.GetSubscriptions(), 1)

		var sub subscriptionsapiV2alpha1.Subscription
		err = yaml.Unmarshal(res.GetSubscriptions()[0], &sub)
		require.NoError(t, err)

		assert.Equal(t, "sub1", sub.Name)
		assert.Equal(t, "namespace-a", sub.Namespace)

		res, err = api.ListSubscriptionsV2(t.Context(), &operatorv1pb.ListSubscriptionsRequest{
			Namespace: "namespace-c",
		})
		require.Error(t, err)
		assert.Empty(t, res.GetSubscriptions())
	})
	t.Run("list resiliencies namespace scoping", func(t *testing.T) {
		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = resiliencyapi.AddToScheme(s)
		require.NoError(t, err)

		av, kind := resiliencyapi.SchemeGroupVersion.WithKind("Resiliency").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{
			Kind:       kind,
			APIVersion: av,
		}
		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&resiliencyapi.Resiliency{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "obj1",
					Namespace: "namespace-a",
				},
			}, &resiliencyapi.Resiliency{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "obj2",
					Namespace: "namespace-b",
				},
			}).
			Build()

		api := NewAPIServer(Options{Client: client}).(*apiServer)

		res, err := api.ListResiliency(pki.ClientGRPCCtx(t), &operatorv1pb.ListResiliencyRequest{
			Namespace: "namespace-a",
		})

		require.NoError(t, err)
		assert.Len(t, res.GetResiliencies(), 1)

		var sub resiliencyapi.Resiliency
		err = yaml.Unmarshal(res.GetResiliencies()[0], &sub)
		require.NoError(t, err)

		assert.Equal(t, "obj1", sub.Name)
		assert.Equal(t, "namespace-a", sub.Namespace)

		res, err = api.ListResiliency(pki.ClientGRPCCtx(t), &operatorv1pb.ListResiliencyRequest{
			Namespace: "namespace-c",
		})
		require.Error(t, err)
		assert.Empty(t, res.GetResiliencies())
	})
	t.Run("list http endpoints namespace scoping", func(t *testing.T) {
		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = httpendpointapi.AddToScheme(s)
		require.NoError(t, err)

		av, kind := httpendpointapi.SchemeGroupVersion.WithKind("HTTPEndpoint").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{
			Kind:       kind,
			APIVersion: av,
		}
		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&httpendpointapi.HTTPEndpoint{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "obj1",
					Namespace: "namespace-a",
				},
			}, &httpendpointapi.HTTPEndpoint{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "obj2",
					Namespace: "namespace-b",
				},
			}).
			Build()

		api := NewAPIServer(Options{Client: client}).(*apiServer)

		res, err := api.ListHTTPEndpoints(pki.ClientGRPCCtx(t), &operatorv1pb.ListHTTPEndpointsRequest{
			Namespace: "namespace-a",
		})

		require.NoError(t, err)
		assert.Len(t, res.GetHttpEndpoints(), 1)

		var endpoint httpendpointapi.HTTPEndpoint
		err = yaml.Unmarshal(res.GetHttpEndpoints()[0], &endpoint)
		require.NoError(t, err)

		assert.Equal(t, "obj1", endpoint.Name)
		assert.Equal(t, "namespace-a", endpoint.Namespace)

		res, err = api.ListHTTPEndpoints(t.Context(), &operatorv1pb.ListHTTPEndpointsRequest{
			Namespace: "namespace-c",
		})
		require.Error(t, err)
		assert.Empty(t, res.GetHttpEndpoints())
	})
	t.Run("list mcp servers namespace scoping", func(t *testing.T) {
		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		require.NoError(t, mcpserverapi.AddToScheme(s))

		av, kind := mcpserverapi.SchemeGroupVersion.WithKind("MCPServer").ToAPIVersionAndKind()
		typeMeta := metav1.TypeMeta{
			Kind:       kind,
			APIVersion: av,
		}
		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&mcpserverapi.MCPServer{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "github",
					Namespace: "namespace-a",
				},
				Spec: mcpserverapi.MCPServerSpec{
					Endpoint: mcpserverapi.MCPEndpoint{
						StreamableHTTP: &mcpserverapi.MCPStreamableHTTP{URL: "https://api.githubcopilot.com/mcp/"},
					},
				},
			}, &mcpserverapi.MCPServer{
				TypeMeta: typeMeta,
				ObjectMeta: metav1.ObjectMeta{
					Name:      "other",
					Namespace: "namespace-b",
				},
				Spec: mcpserverapi.MCPServerSpec{
					Endpoint: mcpserverapi.MCPEndpoint{
						StreamableHTTP: &mcpserverapi.MCPStreamableHTTP{URL: "https://other.example.com/mcp/"},
					},
				},
			}).
			Build()

		api := NewAPIServer(Options{Client: client}).(*apiServer)

		res, err := api.ListMCPServers(pki.ClientGRPCCtx(t), &operatorv1pb.ListMCPServersRequest{
			Namespace: "namespace-a",
		})
		require.NoError(t, err)
		assert.Len(t, res.GetMcpServers(), 1)

		var srv mcpserverapi.MCPServer
		require.NoError(t, yaml.Unmarshal(res.GetMcpServers()[0], &srv))
		assert.Equal(t, "github", srv.Name)
		assert.Equal(t, "namespace-a", srv.Namespace)

		res, err = api.ListMCPServers(pki.ClientGRPCCtx(t), &operatorv1pb.ListMCPServersRequest{
			Namespace: "namespace-c",
		})
		require.Error(t, err)
		assert.Empty(t, res.GetMcpServers())
	})
}

func TestProcessHTTPEndpointSecrets(t *testing.T) {
	e := httpendpointapi.HTTPEndpoint{
		Spec: httpendpointapi.HTTPEndpointSpec{
			BaseURL: "http://test.com/",
			Headers: []commonapi.NameValuePair{
				{
					Name: "test1",
					SecretKeyRef: commonapi.SecretKeyRef{
						Name: "secret1",
						Key:  "key1",
					},
				},
			},
		},
		Auth: httpendpointapi.Auth{
			SecretStore: "secretstore",
		},
	}
	t.Run("secret ref exists, not kubernetes secret store, no error", func(t *testing.T) {
		err := processHTTPEndpointSecrets(t.Context(), &e, "default", nil)
		require.NoError(t, err)
	})

	t.Run("secret ref exists, kubernetes secret store, secret extracted", func(t *testing.T) {
		e.SecretStore = kubernetesSecretStore
		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secret1",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"key1": []byte("value1"),
				},
			}).
			Build()
		require.NoError(t, processHTTPEndpointSecrets(t.Context(), &e, "default", client))
		enc := base64.StdEncoding.EncodeToString([]byte("value1"))
		jsonEnc, err := json.Marshal(enc)
		require.NoError(t, err)
		assert.JSONEq(t, string(jsonEnc), string(e.Spec.Headers[0].Value.Raw))
	})

	t.Run("secret ref exists, default kubernetes secret store, secret extracted", func(t *testing.T) {
		e.SecretStore = ""
		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)

		err = corev1.AddToScheme(s)
		require.NoError(t, err)

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secret1",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"key1": []byte("value1"),
				},
			}).
			Build()

		require.NoError(t, processHTTPEndpointSecrets(t.Context(), &e, "default", client))

		enc := base64.StdEncoding.EncodeToString([]byte("value1"))
		jsonEnc, err := json.Marshal(enc)
		require.NoError(t, err)
		assert.JSONEq(t, string(jsonEnc), string(e.Spec.Headers[0].Value.Raw))
	})
}

func TestProcessMCPServerSecrets(t *testing.T) {
	makeServer := func(secretStore *string) mcpserverapi.MCPServer {
		s := mcpserverapi.MCPServer{}
		s.Spec.Endpoint.StreamableHTTP = &mcpserverapi.MCPStreamableHTTP{
			URL: "http://example.com",
			Headers: []commonapi.NameValuePair{
				{
					Name: "Authorization",
					SecretKeyRef: commonapi.SecretKeyRef{
						Name: "mcp-secret",
						Key:  "token",
					},
				},
			},
		}
		if secretStore != nil {
			s.Spec.Endpoint.StreamableHTTP.Auth = &mcpserverapi.MCPAuth{SecretStore: secretStore}
		}
		return s
	}

	t.Run("secret ref exists, not kubernetes secret store, no error", func(t *testing.T) {
		store := "secretstore"
		srv := makeServer(&store)
		err := processMCPServerSecrets(t.Context(), &srv, "default", nil)
		require.NoError(t, err)
		// value should not have been resolved
		assert.Empty(t, srv.Spec.Endpoint.StreamableHTTP.Headers[0].Value.Raw)
	})

	t.Run("secret ref exists, kubernetes secret store, secret extracted", func(t *testing.T) {
		store := kubernetesSecretStore
		srv := makeServer(&store)

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)
		require.NoError(t, corev1.AddToScheme(s))

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "mcp-secret", Namespace: "default"},
				Data:       map[string][]byte{"token": []byte("my-token")},
			}).
			Build()

		require.NoError(t, processMCPServerSecrets(t.Context(), &srv, "default", client))
		enc := base64.StdEncoding.EncodeToString([]byte("my-token"))
		jsonEnc, _ := json.Marshal(enc)
		assert.JSONEq(t, string(jsonEnc), string(srv.Spec.Endpoint.StreamableHTTP.Headers[0].Value.Raw))
	})

	t.Run("secret ref exists, nil auth (default kubernetes), secret extracted", func(t *testing.T) {
		srv := makeServer(nil)
		srv.Spec.Endpoint.StreamableHTTP.Auth = nil // ensure nil auth defaults to kubernetes

		s := runtime.NewScheme()
		err := scheme.AddToScheme(s)
		require.NoError(t, err)
		require.NoError(t, corev1.AddToScheme(s))

		client := fake.NewClientBuilder().
			WithScheme(s).
			WithObjects(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "mcp-secret", Namespace: "default"},
				Data:       map[string][]byte{"token": []byte("my-token")},
			}).
			Build()

		require.NoError(t, processMCPServerSecrets(t.Context(), &srv, "default", client))
		enc := base64.StdEncoding.EncodeToString([]byte("my-token"))
		jsonEnc, _ := json.Marshal(enc)
		assert.JSONEq(t, string(jsonEnc), string(srv.Spec.Endpoint.StreamableHTTP.Headers[0].Value.Raw))
	})
}

func TestMCPServerUpdate(t *testing.T) {
	appID := spiffeid.RequireFromString("spiffe://example.org/ns/ns1/app1")
	serverID := spiffeid.RequireFromString("spiffe://example.org/ns/dapr-system/dapr-operator")
	pki := test.GenPKI(t, test.PKIOptions{
		LeafID:   serverID,
		ClientID: appID,
	})

	s := runtime.NewScheme()
	err := scheme.AddToScheme(s)
	require.NoError(t, err)
	require.NoError(t, corev1.AddToScheme(s))

	client := fake.NewClientBuilder().WithScheme(s).Build()

	t.Run("expect error if requesting for different namespace", func(t *testing.T) {
		mockSidecar := &mockMCPServerUpdateServer{ctx: pki.ClientGRPCCtx(t)}
		api := NewAPIServer(Options{Client: client}).(*apiServer)

		err := api.MCPServerUpdate(&operatorv1pb.MCPServerUpdateRequest{
			Namespace: "ns2",
		}, mockSidecar)

		require.Error(t, err)
		st, ok := status.FromError(err)
		require.True(t, ok)
		assert.Equal(t, codes.PermissionDenied, st.Code())
		assert.Equal(t, int64(0), mockSidecar.Calls.Load())
	})

	t.Run("skip sidecar update if namespace doesn't match", func(t *testing.T) {
		srv := mcpserverapi.MCPServer{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns2"},
		}

		fakeInformer := informerfake.New[mcpserverapi.MCPServer]().
			WithWatchUpdates(func(context.Context, string) (<-chan *informer.Event[mcpserverapi.MCPServer], context.CancelFunc, error) {
				ch := make(chan *informer.Event[mcpserverapi.MCPServer])
				go func() {
					ch <- &informer.Event[mcpserverapi.MCPServer]{
						Manifest: srv,
						Type:     operatorv1pb.ResourceEventType_CREATED,
					}
					close(ch)
				}()
				return ch, func() {}, nil
			})

		mockSidecar := &mockMCPServerUpdateServer{ctx: pki.ClientGRPCCtx(t)}
		api := NewAPIServer(Options{Client: client}).(*apiServer)
		api.mcpServerInformer = fakeInformer

		require.NoError(t, api.MCPServerUpdate(&operatorv1pb.MCPServerUpdateRequest{
			Namespace: "ns1",
		}, mockSidecar))

		assert.Equal(t, int64(0), mockSidecar.Calls.Load())
	})

	t.Run("sidecar is updated when MCP server namespace is a match", func(t *testing.T) {
		srv := mcpserverapi.MCPServer{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns1"},
		}

		fakeInformer := informerfake.New[mcpserverapi.MCPServer]().
			WithWatchUpdates(func(context.Context, string) (<-chan *informer.Event[mcpserverapi.MCPServer], context.CancelFunc, error) {
				ch := make(chan *informer.Event[mcpserverapi.MCPServer])
				go func() {
					ch <- &informer.Event[mcpserverapi.MCPServer]{
						Manifest: srv,
						Type:     operatorv1pb.ResourceEventType_CREATED,
					}
					close(ch)
				}()
				return ch, func() {}, nil
			})

		mockSidecar := &mockMCPServerUpdateServer{ctx: pki.ClientGRPCCtx(t)}
		api := NewAPIServer(Options{Client: client}).(*apiServer)
		api.mcpServerInformer = fakeInformer

		require.NoError(t, api.MCPServerUpdate(&operatorv1pb.MCPServerUpdateRequest{
			Namespace: "ns1",
		}, mockSidecar))

		assert.Equal(t, int64(1), mockSidecar.Calls.Load())
	})
}

func Test_Ready(t *testing.T) {
	tests := map[string]struct {
		readyCh func() chan struct{}
		ctx     func() context.Context
		expErr  bool
	}{
		"if readyCh is closed, then expect no error": {
			readyCh: func() chan struct{} {
				ch := make(chan struct{})
				close(ch)
				return ch
			},
			ctx:    t.Context,
			expErr: false,
		},
		"if context is cancelled, then expect error": {
			readyCh: func() chan struct{} {
				ch := make(chan struct{})
				return ch
			},
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
			expErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := (&apiServer{readyCh: test.readyCh()}).Ready(test.ctx())
			assert.Equal(t, test.expErr, err != nil, err)
		})
	}
}
