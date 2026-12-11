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

package channels

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"golang.org/x/net/http2"

	"github.com/dapr/dapr/pkg/actors/callbackstream"
	"github.com/dapr/dapr/pkg/api/grpc/manager"
	commonapi "github.com/dapr/dapr/pkg/apis/common"
	httpendpapi "github.com/dapr/dapr/pkg/apis/httpEndpoint/v1alpha1"
	"github.com/dapr/dapr/pkg/channel"
	grpcchannel "github.com/dapr/dapr/pkg/channel/grpc"
	channelhttp "github.com/dapr/dapr/pkg/channel/http"
	compmiddlehttp "github.com/dapr/dapr/pkg/components/middleware/http"
	"github.com/dapr/dapr/pkg/config"
	"github.com/dapr/dapr/pkg/config/protocol"
	"github.com/dapr/dapr/pkg/middleware"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	"github.com/dapr/dapr/pkg/runtime/meta"
	"github.com/dapr/dapr/pkg/runtime/registry"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.channels")

type Options struct {
	// Registry is the all-component registry.
	Registry *registry.Registry

	// ComponentStore is the component store.
	ComponentStore *compstore.ComponentStore

	// Metadata is the metadata helper.
	Meta *meta.Meta

	// AppConnectionConfig is the application connection configuration.
	AppConnectionConfig config.AppConnectionConfig

	// GlobalConfig is the global configuration.
	GlobalConfig *config.Configuration

	// AppMiddlware is the application middleware.
	AppMiddleware middleware.HTTP

	// MaxRequestBodySize is the maximum request body size, in bytes.
	MaxRequestBodySize int

	// ReadBufferSize is the read buffer size, in bytes
	ReadBufferSize int

	GRPC              *manager.Manager
	AppAPIToken       string
	AppAPITokenHeader string

	// ActorCallbackStream is the runtime-owned stream manager attached to
	// the gRPC app channel, if any. Its event loop is driven by the
	// runtime's RunnerCloserManager.
	ActorCallbackStream *callbackstream.Manager
}

type Channels struct {
	registry            *compmiddlehttp.Registry
	compStore           *compstore.ComponentStore
	meta                *meta.Meta
	appConnectionConfig config.AppConnectionConfig
	tracingSpec         *config.TracingSpec
	maxRequestBodySize  int
	appMiddlware        middleware.HTTP
	httpClient          *http.Client
	urlHTTPClient       *http.Client
	grpc                *manager.Manager
	actorCallbackStream *callbackstream.Manager

	appAPIToken       string
	appAPITokenHeader string
	appChannel        channel.AppChannel
	endpChannels      map[string]channel.HTTPEndpointAppChannel
	httpEndpChannel   channel.AppChannel
	lock              sync.RWMutex
}

func New(opts Options) *Channels {
	return &Channels{
		registry:            opts.Registry.HTTPMiddlewares(),
		compStore:           opts.ComponentStore,
		meta:                opts.Meta,
		appConnectionConfig: opts.AppConnectionConfig,
		tracingSpec:         opts.GlobalConfig.Spec.TracingSpec,
		maxRequestBodySize:  opts.MaxRequestBodySize,
		appMiddlware:        opts.AppMiddleware,
		grpc:                opts.GRPC,
		actorCallbackStream: opts.ActorCallbackStream,
		appAPIToken:         opts.AppAPIToken,
		appAPITokenHeader:   opts.AppAPITokenHeader,
		httpClient:          appHTTPClient(opts.AppConnectionConfig, opts.GlobalConfig, opts.ReadBufferSize),
		urlHTTPClient:       urlTargetHTTPClient(opts.AppConnectionConfig, opts.GlobalConfig, opts.ReadBufferSize),
		endpChannels:        make(map[string]channel.HTTPEndpointAppChannel),
	}
}

func (c *Channels) Refresh() error {
	c.lock.Lock()
	defer c.lock.Unlock()

	log.Debug("Refreshing channels")

	httpEndpChannel, err := channelhttp.CreateHTTPChannel(c.httpEndpointsChannelConfig())
	if err != nil {
		return fmt.Errorf("failed to create external HTTP app channel: %w", err)
	}

	endpChannels, err := c.initEndpointChannels()
	if err != nil {
		return fmt.Errorf("failed to create HTTP endpoints channels: %w", err)
	}

	c.httpEndpChannel = httpEndpChannel
	c.endpChannels = endpChannels

	if c.appConnectionConfig.Port == 0 {
		log.Warn("App channel is not initialized. Did you configure an app-port?")
		return nil
	}

	var appChannel channel.AppChannel
	if c.appConnectionConfig.Protocol.IsHTTP() {
		// Create a HTTP channel
		appChannel, err = channelhttp.CreateHTTPChannel(c.appHTTPChannelConfig())
		if err != nil {
			return fmt.Errorf("failed to create HTTP app channel: %w", err)
		}

		appChannel.(*channelhttp.Channel).SetAppHealthCheckPath(c.appConnectionConfig.HealthCheckHTTPPath)
	} else {
		// create gRPC app channel
		appChannel, err = c.grpc.GetAppChannel()
		if err != nil {
			return fmt.Errorf("failed to create gRPC app channel: %w", err)
		}
		// Inject the runtime-owned actor callback stream manager so the
		// gRPC API handler and the actor transport can route over the
		// SubscribeActorEventsAlpha1 stream.
		if gc, ok := appChannel.(*grpcchannel.Channel); ok && c.actorCallbackStream != nil {
			gc.SetActorCallbackStream(c.actorCallbackStream)
		}
	}

	c.appChannel = appChannel

	log.Debug("Channels refreshed")

	return nil
}

func (c *Channels) AppChannel() channel.AppChannel {
	c.lock.RLock()
	defer c.lock.RUnlock()

	return c.appChannel
}

// ActorCallbackStream returns the runtime-owned actor callback stream
// manager. It is available even when no app channel exists (no app-port
// configured): apps hosting actors over SubscribeActorEventsAlpha1 dial
// daprd themselves and do not need to listen on any port.
func (c *Channels) ActorCallbackStream() *callbackstream.Manager {
	return c.actorCallbackStream
}

func (c *Channels) HTTPEndpointsAppChannel() channel.HTTPEndpointAppChannel {
	c.lock.RLock()
	defer c.lock.RUnlock()

	return c.httpEndpChannel
}

func (c *Channels) EndpointChannels() map[string]channel.HTTPEndpointAppChannel {
	c.lock.RLock()
	defer c.lock.RUnlock()

	return c.endpChannels
}

func (c *Channels) AppHTTPClient() *http.Client {
	return c.httpClient
}

// AppHTTPEndpoint Returns the HTTP endpoint for the app.
func (c *Channels) AppHTTPEndpoint() string {
	// Application protocol is "http" or "https"
	port := strconv.Itoa(c.appConnectionConfig.Port)
	switch c.appConnectionConfig.Protocol {
	case protocol.HTTPProtocol, protocol.H2CProtocol:
		return "http://" + c.appConnectionConfig.ChannelAddress + ":" + port
	case protocol.HTTPSProtocol:
		return "https://" + c.appConnectionConfig.ChannelAddress + ":" + port
	default:
		return ""
	}
}

func (c *Channels) appHTTPChannelConfig() channelhttp.ChannelConfiguration {
	conf := channelhttp.ChannelConfiguration{
		CompStore:          c.compStore,
		MaxConcurrency:     c.appConnectionConfig.MaxConcurrency,
		Middleware:         c.appMiddlware,
		TracingSpec:        c.tracingSpec,
		MaxRequestBodySize: c.maxRequestBodySize,
	}

	conf.Endpoint = c.AppHTTPEndpoint()
	conf.Client = c.httpClient
	conf.AppAPIToken = c.appAPIToken
	conf.AppAPITokenHeader = c.appAPITokenHeader

	return conf
}

// httpEndpointsChannelConfig returns the configuration of the channel used to
// invoke http(s):// URLs and HTTPEndpoint resources that have no dedicated
// channel. It is the app channel configuration without the app API token: the
// token authenticates daprd to the local app only and must never be sent to an
// external host. Nor does it use the app's HTTP client, whose TLS settings are
// for the local app only.
func (c *Channels) httpEndpointsChannelConfig() channelhttp.ChannelConfiguration {
	conf := c.appHTTPChannelConfig()
	conf.AppAPIToken = ""
	conf.Client = c.urlHTTPClient

	return conf
}

func (c *Channels) initEndpointChannels() (map[string]channel.HTTPEndpointAppChannel, error) {
	// Create dedicated app channels for known app endpoints
	endpoints := c.compStore.ListHTTPEndpoints()

	channels := make(map[string]channel.HTTPEndpointAppChannel, len(endpoints))
	if len(endpoints) > 0 {
		for _, e := range endpoints {
			conf, err := c.getHTTPEndpointAppChannel(e)
			if err != nil {
				return nil, err
			}

			ch, err := channelhttp.CreateHTTPChannel(conf)
			if err != nil {
				return nil, err
			}

			channels[e.Name] = ch
		}
	}

	return channels, nil
}

func (c *Channels) getHTTPEndpointAppChannel(endpoint httpendpapi.HTTPEndpoint) (channelhttp.ChannelConfiguration, error) {
	conf := channelhttp.ChannelConfiguration{
		CompStore:          c.compStore,
		MaxConcurrency:     c.appConnectionConfig.MaxConcurrency,
		Middleware:         c.appMiddlware,
		MaxRequestBodySize: c.maxRequestBodySize,
		TracingSpec:        c.tracingSpec,
	}

	var tlsConfig *tls.Config

	if endpoint.HasTLSRootCA() {
		ca := endpoint.Spec.ClientTLS.RootCA.Value.String()
		caCertPool := x509.NewCertPool()

		if !caCertPool.AppendCertsFromPEM([]byte(ca)) {
			return channelhttp.ChannelConfiguration{}, fmt.Errorf("failed to add root cert to cert pool for http endpoint %s", endpoint.Name)
		}

		tlsConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    caCertPool,
		}
	}

	if endpoint.HasTLSPrivateKey() {
		cert, err := tls.X509KeyPair([]byte(endpoint.Spec.ClientTLS.Certificate.Value.String()), []byte(endpoint.Spec.ClientTLS.PrivateKey.Value.String()))
		if err != nil {
			return channelhttp.ChannelConfiguration{}, fmt.Errorf("failed to load client certificate for http endpoint %s: %w", endpoint.Name, err)
		}

		if tlsConfig == nil {
			tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}

		tlsConfig.Certificates = []tls.Certificate{cert}
	}

	if endpoint.Spec.ClientTLS != nil && endpoint.Spec.ClientTLS.Renegotiation != nil {
		switch *endpoint.Spec.ClientTLS.Renegotiation {
		case commonapi.NegotiateNever:
			tlsConfig.Renegotiation = tls.RenegotiateNever
		case commonapi.NegotiateOnceAsClient:
			tlsConfig.Renegotiation = tls.RenegotiateOnceAsClient
		case commonapi.NegotiateFreelyAsClient:
			tlsConfig.Renegotiation = tls.RenegotiateFreelyAsClient
		default:
			return channelhttp.ChannelConfiguration{}, fmt.Errorf("invalid renegotiation value %s for http endpoint %s", *endpoint.Spec.ClientTLS.Renegotiation, endpoint.Name)
		}
	}

	dialer := &net.Dialer{
		Timeout: 15 * time.Second,
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSHandshakeTimeout = 15 * time.Second
	tr.TLSClientConfig = tlsConfig
	tr.DialContext = dialer.DialContext

	conf.Client = &http.Client{
		Timeout:       0,
		Transport:     tr,
		CheckRedirect: httpEndpointCheckRedirect(endpoint),
	}

	return conf, nil
}

// httpEndpointCheckRedirect returns the redirect policy for an HTTP endpoint
// client. The headers configured in the endpoint's spec are credentials for the
// baseUrl origin only: net/http copies them onto every redirected request (it
// only drops Authorization and Cookie, and only when the host name changes),
// so they are removed here whenever a redirect leaves that origin.
func httpEndpointCheckRedirect(endpoint httpendpapi.HTTPEndpoint) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		// Keep the limit applied by the default policy
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}

		// via[0] is the original request, whose URL is built from the baseUrl
		if req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
			for _, hdr := range endpoint.Spec.Headers {
				req.Header.Del(hdr.Name)
			}
		}

		return nil
	}
}

// urlTargetHTTPClient returns the client used to invoke http(s):// URLs. The
// client for the local app skips certificate verification when the app
// protocol is https, and sends every request as cleartext HTTP/2 when it is
// h2c. Neither may apply to an https:// URL, which names another host: those
// are sent with a client that verifies the server certificate. An http:// URL
// keeps the app's transport.
func urlTargetHTTPClient(connConfig config.AppConnectionConfig, globalConfig *config.Configuration, readBufferSize int) *http.Client {
	client := appHTTPClient(connConfig, globalConfig, readBufferSize)
	if connConfig.Protocol != protocol.HTTPSProtocol && connConfig.Protocol != protocol.H2CProtocol {
		return client
	}

	verifying := appHTTPClient(config.AppConnectionConfig{Protocol: protocol.HTTPProtocol}, globalConfig, readBufferSize)
	client.Transport = schemeTransport{http: client.Transport, https: verifying.Transport}
	return client
}

// schemeTransport sends https requests with one transport and all others with
// another.
type schemeTransport struct {
	http  http.RoundTripper
	https http.RoundTripper
}

func (s schemeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "https" {
		return s.https.RoundTrip(req)
	}
	return s.http.RoundTrip(req)
}

// appHTTPClient Initializes the appHTTPClient property.
func appHTTPClient(connConfig config.AppConnectionConfig, globalConfig *config.Configuration, readBufferSize int) *http.Client {
	var transport http.RoundTripper

	if connConfig.Protocol == protocol.H2CProtocol {
		// Enable HTTP/2 Cleartext transport
		transport = &http2.Transport{ //nolint:staticcheck
			AllowHTTP: true, // To enable using "http" as protocol
			DialTLS: func(network, addr string, _ *tls.Config) (net.Conn, error) {
				// Return the TCP socket without TLS
				return net.Dial(network, addr)
			},
			// TODO: This may not be exactly the same as "MaxResponseHeaderBytes" so check before enabling this
			// MaxHeaderListSize: uint32(a.runtimeConfig.readBufferSize),
		}
	} else {
		var tlsConfig *tls.Config
		if connConfig.Protocol == protocol.HTTPSProtocol {
			tlsConfig = &tls.Config{
				InsecureSkipVerify: true, //nolint:gosec
				MinVersion:         channel.AppChannelMinTLSVersion,
			}
		}

		ts := http.DefaultTransport.(*http.Transport).Clone()
		ts.ForceAttemptHTTP2 = false
		ts.TLSClientConfig = tlsConfig
		ts.ReadBufferSize = readBufferSize
		ts.MaxResponseHeaderBytes = int64(readBufferSize)
		ts.MaxConnsPerHost = 1024
		ts.MaxIdleConns = 64 // A local channel connects to a single host
		ts.MaxIdleConnsPerHost = 64
		transport = ts
	}

	// Initialize this property in the object, and then pass it to the HTTP channel and the actors runtime (for health checks)
	// We want to re-use the same client so TCP sockets can be re-used efficiently across everything that communicates with the app
	// This is especially useful if the app supports HTTP/2
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
