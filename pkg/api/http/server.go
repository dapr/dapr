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
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	// Import pprof that automatically registers itself in the default server mux.
	// Putting "nolint:gosec" here because the linter points out this is automatically exposed on the default server mux, but we only use that in the profiling server.
	//nolint:gosec
	_ "net/http/pprof"

	chi "github.com/go-chi/chi/v5"
	"github.com/go-chi/cors"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c" //nolint:staticcheck

	"github.com/dapr/dapr/pkg/api/http/endpoints"
	"github.com/dapr/dapr/pkg/api/listen"
	"github.com/dapr/dapr/pkg/config"
	corsDapr "github.com/dapr/dapr/pkg/cors"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	diagUtils "github.com/dapr/dapr/pkg/diagnostics/utils"
	"github.com/dapr/dapr/pkg/middleware"
	"github.com/dapr/dapr/pkg/responsewriter"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/kit/logger"
	kitstrings "github.com/dapr/kit/strings"
)

var (
	log     = logger.NewLogger("dapr.runtime.http")
	infoLog = logger.NewLogger("dapr.runtime.http-info")
)

// Server is an interface for the Dapr HTTP server.
type Server interface {
	io.Closer
	StartNonBlocking(ctx context.Context) error
}

type server struct {
	config             ServerConfig
	tracingSpec        config.TracingSpec
	metricSpec         config.MetricSpec
	middleware         middleware.HTTP
	api                API
	apiSpec            config.APISpec
	servers            []*http.Server
	profilingListeners []net.Listener
	wg                 sync.WaitGroup
	unused             unusedConns
}

// unusedConns tracks the connections that were accepted but have not sent a
// request yet. http.Server.Shutdown waits up to 5 seconds for each of them
// (golang/go#22682), which is the whole default graceful shutdown period, so
// they are closed when the server closes.
type unusedConns struct {
	lock   sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

func (u *unusedConns) connState(conn net.Conn, state http.ConnState) {
	u.lock.Lock()
	defer u.lock.Unlock()

	if state != http.StateNew {
		delete(u.conns, conn)
		return
	}

	if u.closed {
		conn.Close()
		return
	}

	if u.conns == nil {
		u.conns = make(map[net.Conn]struct{})
	}
	u.conns[conn] = struct{}{}
}

func (u *unusedConns) close() {
	u.lock.Lock()
	defer u.lock.Unlock()

	u.closed = true
	for conn := range u.conns {
		conn.Close()
	}
	u.conns = nil
}

// NewServerOpts are the options for NewServer.
type NewServerOpts struct {
	API         API
	Config      ServerConfig
	TracingSpec config.TracingSpec
	MetricSpec  config.MetricSpec
	Middleware  middleware.HTTP
	APISpec     config.APISpec
}

// NewServer returns a new HTTP server.
func NewServer(opts NewServerOpts) Server {
	infoLog.SetOutputLevel(logger.LogLevel("info"))
	return &server{
		api:         opts.API,
		config:      opts.Config,
		tracingSpec: opts.TracingSpec,
		metricSpec:  opts.MetricSpec,
		middleware:  opts.Middleware,
		apiSpec:     opts.APISpec,
	}
}

// StartNonBlocking starts a new server in a goroutine.
func (s *server) StartNonBlocking(ctx context.Context) error {
	// Create a chi router and add middlewares
	r := s.getRouter()
	apiEndpoints := s.allowedEndpoints(s.api.APIEndpoints())
	s.useMaxBodySize(r, apiEndpoints)
	s.useContextSetup(r)
	s.useTracing(r)
	s.useMetrics(r)
	s.useCors(r)
	// register API authentication middleware after CORS middleware
	s.useAPIAuthentication(r)
	s.useComponents(r)
	s.useAPILogging(r)

	// Add all routes
	s.setupRoutes(r, apiEndpoints)

	var listeners []net.Listener
	var profilingListeners []net.Listener
	if s.config.UnixDomainSocket != "" {
		socket := fmt.Sprintf("%s/dapr-%s-http.socket", s.config.UnixDomainSocket, s.config.AppID)
		l, err := net.Listen("unix", socket)
		if err != nil {
			return err
		}
		log.Infof("HTTP server listening on UNIX socket: %s", socket)
		listeners = append(listeners, l)
	} else {
		for _, apiListenAddress := range s.config.APIListenAddresses {
			addr := apiListenAddress + ":" + strconv.Itoa(s.config.Port)
			l, err := listen.TCP(ctx, addr)
			if err != nil {
				log.Debugf("Failed to listen for HTTP server on TCP address %s with error: %v", addr, err)
			} else {
				log.Infof("HTTP server listening on TCP address: %s", addr)
				listeners = append(listeners, l)
			}
		}
	}
	if len(listeners) == 0 {
		return errors.New("could not listen on any endpoint")
	}

	// Create a handler with support for HTTP/2 Cleartext
	var handler http.Handler = r
	if !kitstrings.IsTruthy(os.Getenv("DAPR_HTTP_DISABLE_H2C")) {
		handler = h2c.NewHandler(r, &http2.Server{}) //nolint:staticcheck
	}

	for _, listener := range listeners {
		// srv is created in a loop because each instance
		// has a handle on the underlying listener.
		srv := &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			MaxHeaderBytes:    s.config.ReadBufferSize,
			ConnState:         s.unused.connState,
			Addr:              listener.Addr().String(),
		}
		s.servers = append(s.servers, srv)

		s.wg.Add(1)
		go func(l net.Listener) {
			defer s.wg.Done()
			if err := srv.Serve(l); err != http.ErrServerClosed {
				log.Fatal(err)
			}
		}(listener)
	}

	// Start the public HTTP server
	if s.config.PublicPort != nil {
		publicR := s.getRouter()
		s.useMaxBodySize(publicR, s.api.PublicEndpoints())
		s.useContextSetup(publicR)
		s.useTracing(publicR)
		s.useMetrics(publicR)

		s.setupRoutes(publicR, s.api.PublicEndpoints())

		healthServer := &http.Server{
			Addr:              fmt.Sprintf("%s:%d", s.config.PublicListenAddress, *s.config.PublicPort),
			Handler:           publicR,
			ReadHeaderTimeout: 10 * time.Second,
			MaxHeaderBytes:    s.config.ReadBufferSize,
			ConnState:         s.unused.connState,
		}
		s.servers = append(s.servers, healthServer)

		s.wg.Go(func() {
			if err := healthServer.ListenAndServe(); err != http.ErrServerClosed {
				log.Fatal(err)
			}
		})
	}

	if s.config.EnableProfiling {
		for _, apiListenAddress := range s.config.APIListenAddresses {
			addr := apiListenAddress + ":" + strconv.Itoa(s.config.ProfilePort)
			pl, err := listen.TCP(ctx, addr)
			if err != nil {
				log.Debugf("Failed to listen for profiling server on TCP address %s with error: %v", addr, err)
			} else {
				log.Infof("HTTP profiling server listening on: %s", addr)
				profilingListeners = append(profilingListeners, pl)
			}
		}

		if len(profilingListeners) == 0 {
			return errors.New("could not listen on any endpoint for profiling API")
		}

		s.profilingListeners = profilingListeners
		for _, listener := range profilingListeners {
			// profServer is created in a loop because each instance
			// has a handle on the underlying listener.
			profServer := &http.Server{
				// pprof is automatically registered in the DefaultServerMux
				Handler:           http.DefaultServeMux,
				ReadHeaderTimeout: 10 * time.Second,
				MaxHeaderBytes:    s.config.ReadBufferSize,
				ConnState:         s.unused.connState,
			}
			s.servers = append(s.servers, profServer)

			s.wg.Add(1)
			go func(l net.Listener) {
				defer s.wg.Done()
				if err := profServer.Serve(l); err != http.ErrServerClosed {
					log.Fatal(err)
				}
			}(listener)
		}
	}

	return nil
}

func (s *server) Close() error {
	closeServer := func(ctx context.Context, srv *http.Server) error {
		// This calls `Close()` on the underlying listener.
		err := srv.Shutdown(ctx)
		// Error will be ErrServerClosed if everything went well
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}

	// We don't want to use a concurrency.RunnerManager here because the context
	// would be canceled as soon as the first server is closed and returns.
	// Rather, we want the context to cancel after the timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s.unused.close()

	s.wg.Add(len(s.servers))
	errs := make([]error, len(s.servers))
	for i, server := range s.servers {
		go func(i int, srv *http.Server) {
			defer s.wg.Done()
			log.Infof("Closing HTTP server %s…", srv.Addr)
			errs[i] = closeServer(ctx, srv)
		}(i, server)
	}

	s.wg.Wait()

	return errors.Join(errs...)
}

func (s *server) getRouter() *chi.Mux {
	r := chi.NewRouter()
	r.Use(CleanPathMiddleware, StripSlashesMiddleware)
	return r
}

func (s *server) useTracing(r chi.Router) {
	if !diagUtils.IsTracingEnabled(s.tracingSpec.SamplingRate) {
		return
	}

	log.Info("Enabled tracing HTTP middleware")
	r.Use(func(next http.Handler) http.Handler {
		return diag.HTTPTraceMiddleware(next, s.config.AppID, s.tracingSpec)
	})
}

func (s *server) useMetrics(r chi.Router) {
	if !s.metricSpec.GetEnabled() {
		return
	}

	log.Info("Enabled metrics HTTP middleware")
	r.Use(diag.DefaultHTTPMonitoring.HTTPMiddleware)
}

// useMaxBodySize limits the size of request bodies before any other
// middleware runs, so the middleware pipeline is never invoked with an
// unbounded body. Endpoints that opt out via SkipRequestBodySizeLimit (for
// example streaming uploads) are registered on a separate chi.Mux that the
// middleware consults, so exemptions follow the router's own route matching.
//
// apiEndpoints must already be filtered by the API allowlist/denylist (see
// allowedEndpoints) so that a disallowed endpoint can never be used to bypass
// the limit.
func (s *server) useMaxBodySize(r chi.Router, apiEndpoints []endpoints.Endpoint) {
	if s.config.MaxRequestBodySize <= 0 {
		return
	}

	exempt := chi.NewRouter()
	for _, e := range apiEndpoints {
		if !e.Settings.SkipRequestBodySizeLimit {
			continue
		}
		path := "/" + e.Version + "/" + e.Route
		if len(e.Methods) == 0 {
			exempt.Handle(path, http.NotFoundHandler())
			continue
		}
		for _, m := range e.Methods {
			exempt.Method(m, path, http.NotFoundHandler())
		}
	}

	log.Infof("Enabled max body size HTTP middleware with size %d bytes", s.config.MaxRequestBodySize)

	r.Use(MaxBodySizeMiddleware(int64(s.config.MaxRequestBodySize), exempt))
}

func (s *server) useContextSetup(mux chi.Router) {
	// Adds an empty `endpoints.EndpointCtxData` value to the context so it can be later set by the handler
	// This context value is used by the logging, tracing, and metrics middlewares
	mux.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := context.WithValue(r.Context(), endpoints.EndpointCtxKey{}, &endpoints.EndpointCtxData{})
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
}

func (s *server) useAPILogging(mux chi.Router) {
	if !s.config.EnableAPILogging {
		return
	}

	mux.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Wrap the writer in a ResponseWriter so we can collect stats such as status code and size
			w = responsewriter.EnsureResponseWriter(w)

			start := time.Now()
			next.ServeHTTP(w, r)

			endpointData, _ := r.Context().Value(endpoints.EndpointCtxKey{}).(*endpoints.EndpointCtxData)
			if endpointData == nil || (endpointData.Settings.IsHealthCheck && !s.config.APILogHealthChecks) {
				return
			}

			fields := make(map[string]any, 7)

			// Report duration in milliseconds
			fields["duration"] = time.Since(start).Milliseconds()

			diag.AddTraceLogFields(r.Context(), fields)

			if s.config.APILoggingObfuscateURLs {
				endpointName := endpointData.GetEndpointName()
				if endpointData.Group != nil && endpointData.Group.MethodName != nil {
					endpointName = endpointData.Group.MethodName(r)
				}
				fields["method"] = endpointName
			} else {
				fields["method"] = r.Method + " " + r.URL.Path
			}
			if userAgent := r.Header.Get("User-Agent"); userAgent != "" {
				fields["useragent"] = userAgent
			}

			if rw, ok := w.(responsewriter.ResponseWriter); ok {
				fields["code"] = rw.Status()
				fields["size"] = rw.Size()
			}

			infoLog.WithFields(fields).Info("HTTP API Called")
		})
	})
}

func (s *server) useComponents(r chi.Router) {
	r.Use(s.middleware)
}

func (s *server) useCors(r chi.Router) {
	if s.config.AllowedOrigins == corsDapr.DefaultAllowedOrigins {
		return
	}
	log.Info("Enabled CORS HTTP middleware")

	if s.config.AllowedOrigins == corsDapr.AllowAllOrigins {
		r.Use(cors.AllowAll().Handler)
		return
	}

	r.Use(cors.New(cors.Options{
		AllowedOrigins: strings.Split(s.config.AllowedOrigins, ","),
		AllowedMethods: []string{
			http.MethodHead,
			http.MethodGet,
			http.MethodPost,
			http.MethodPut,
			http.MethodPatch,
			http.MethodDelete,
		},
		AllowedHeaders: []string{"*"},
		Debug:          false,
	}).Handler)
}

func (s *server) useAPIAuthentication(r chi.Router) {
	token := security.GetAPIToken()
	if token == "" {
		return
	}

	log.Info("Enabled token authentication on HTTP server")
	r.Use(APITokenAuthMiddleware(token))
}

func (s *server) unescapeRequestParametersHandler(next http.Handler) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chiCtx := chi.RouteContext(r.Context())
		if chiCtx != nil {
			err := s.unespaceRequestParametersInContext(chiCtx)
			if err != nil {
				errMsg := err.Error()
				log.Debug(errMsg)
				http.Error(w, errMsg, http.StatusBadRequest)
				return
			}
		}

		next.ServeHTTP(w, r)
	})
}

func (s *server) unespaceRequestParametersInContext(chiCtx *chi.Context) (err error) {
	for i, key := range chiCtx.URLParams.Keys {
		unescape := url.QueryUnescape
		if key == binaryStoreFileNameParam {
			unescape = url.PathUnescape
		}

		chiCtx.URLParams.Values[i], err = unescape(chiCtx.URLParams.Values[i])
		if err != nil {
			return fmt.Errorf("failed to unescape request parameter %q. Error: %w", key, err)
		}
	}

	return nil
}

// allowedEndpoints returns the subset of eps permitted by the API
// allowlist/denylist configured for HTTP.
func (s *server) allowedEndpoints(eps []endpoints.Endpoint) []endpoints.Endpoint {
	allowedAPIs := s.apiSpec.Allowed.GetRulesByProtocol(config.APIAccessRuleProtocolHTTP)
	deniedAPIs := s.apiSpec.Denied.GetRulesByProtocol(config.APIAccessRuleProtocolHTTP)

	allowed := make([]endpoints.Endpoint, 0, len(eps))
	for _, e := range eps {
		if e.IsAllowed(allowedAPIs, deniedAPIs) {
			allowed = append(allowed, e)
		}
	}
	return allowed
}

func (s *server) setupRoutes(r chi.Router, endpoints []endpoints.Endpoint) {
	parameterFinder, _ := regexp.Compile("/{.*}")

	for _, e := range s.allowedEndpoints(endpoints) {
		path := "/" + e.Version + "/" + e.Route
		s.handle(
			e, path, r,
			parameterFinder.MatchString(path),
		)
	}
}

// Add information about the route in the context's value.
func (s *server) addEndpointCtx(e endpoints.Endpoint, next http.Handler) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Here, the context should already have a value in the key which is a nil pointer; we need to populate the value
		// We do it this way because otherwise previous middlewares cannot get the value from the context
		endpointData, _ := r.Context().Value(endpoints.EndpointCtxKey{}).(*endpoints.EndpointCtxData)
		if endpointData != nil {
			endpointData.Group = e.Group
			endpointData.Settings = e.Settings
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) handle(e endpoints.Endpoint, path string, r chi.Router, unescapeParameters bool) {
	var handler http.Handler = e.Handler

	if unescapeParameters {
		handler = s.unescapeRequestParametersHandler(handler)
	}

	handler = s.addEndpointCtx(e, handler)

	handlerFunc := http.HandlerFunc(handler.ServeHTTP)

	// If no method is defined, match any method
	if len(e.Methods) == 0 {
		r.Handle(path, handlerFunc)
	} else {
		for _, m := range e.Methods {
			r.Method(m, path, handlerFunc)
		}
	}

	// Set as fallback method
	if e.Settings.IsFallback {
		r.NotFound(handlerFunc)
		r.MethodNotAllowed(handlerFunc)
	}
}
