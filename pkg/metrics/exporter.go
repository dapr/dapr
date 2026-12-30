/*
Copyright 2024 The Dapr Authors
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

package metrics

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	ocprom "contrib.go.opencensus.io/exporter/prometheus"
	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/dapr/dapr/pkg/healthz"
	"github.com/dapr/dapr/utils"
	"github.com/dapr/kit/logger"
)

const (
	// DefaultMetricNamespace is the prefix of metric name.
	DefaultMetricNamespace = "dapr"
	defaultMetricsPath     = "/"
)

// Exporter is the interface for metrics exporters.
type Exporter interface {
	// Start initializes metrics exporter
	Start(context.Context) error
}

// exporter is the base struct.
type exporter struct {
	namespace     string
	enabled       bool
	port          string
	listenAddress string
	logger        logger.Logger
	htarget       healthz.Target
	handlers      map[string]http.Handler
}

// New creates new metrics Exporter instance with given options.
func New(opts Options) Exporter {
	// TODO: support multiple exporters
	return &exporter{
		htarget:       opts.Healthz.AddTarget("metrics-exporter"),
		namespace:     opts.Namespace,
		logger:        opts.Log,
		enabled:       opts.Enabled,
		port:          opts.Port,
		listenAddress: opts.ListenAddress,
		handlers:      opts.Handlers,
	}
}

// Start initializes and runs the opencensus exporter.
func (e *exporter) Start(ctx context.Context) error {
	if !e.enabled {
		e.htarget.Ready()
		// Block until context is cancelled.
		<-ctx.Done()
		return nil
	}

	port, err := strconv.Atoi(e.port)
	if err != nil {
		return fmt.Errorf("failed to parse metrics port: %w", err)
	}

	// A private registry is used for the opencensus metrics so that
	// restarting the exporter in the same process does not panic with a
	// duplicate collector registration. Go and process collectors are not
	// registered here as the default registry already provides them.
	reg := prom.NewRegistry()

	// The opencensus exporter registers its view collector on reg. The
	// returned handler is not used; reg is gathered below together with the
	// default gatherer.
	_, err = ocprom.NewExporter(ocprom.Options{
		Namespace: e.namespace,
		Registry:  reg,
	})
	if err != nil {
		return fmt.Errorf("failed to create Prometheus exporter: %w", err)
	}

	addr := utils.JoinListenAddress(e.listenAddress, port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", addr, err)
	}
	e.logger.Infof("metrics server started on %s%s", addr, defaultMetricsPath)
	mux := http.NewServeMux()
	// Gather both the private registry (dapr_* opencensus views) and the
	// global default registry. Third party libraries, notably the embedded
	// etcd server in the scheduler, register their collectors on the default
	// registry via package init, so gathering it exposes those metrics
	// (etcd_*, grpc_*, go_*, process_*) on the metrics endpoint without ever
	// registering on the default registry, keeping restarts of this exporter
	// in the same process safe.
	mux.Handle(http.MethodGet+" "+defaultMetricsPath, promhttp.HandlerFor(
		prom.Gatherers{reg, prom.DefaultGatherer},
		promhttp.HandlerOpts{
			ErrorHandling: promhttp.ContinueOnError,
			ErrorLog:      promErrorLogger{e.logger},
		},
	))
	for path, handler := range e.handlers {
		mux.Handle(http.MethodGet+" "+path, handler)
	}

	server := &http.Server{
		Handler:     mux,
		ReadTimeout: time.Second * 10,
	}

	errCh := make(chan error)

	go func() {
		if serr := server.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- fmt.Errorf("failed to run metrics server: %v", serr)
			return
		}
		errCh <- nil
	}()

	e.htarget.Ready()

	select {
	case <-ctx.Done():
	case err = <-errCh:
		close(errCh)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()
	serr := server.Shutdown(ctx)
	if serr != nil {
		// Clients control how long their requests stay in flight, so they must
		// not be able to make shutdown fail. Close what is left and carry on.
		e.logger.Warnf("metrics server did not shut down gracefully, closing remaining connections: %v", serr)
		serr = server.Close()
	}
	return errors.Join(serr, err, <-errCh)
}

// promErrorLogger adapts the dapr logger to the promhttp.Logger interface.
type promErrorLogger struct {
	log logger.Logger
}

func (p promErrorLogger) Println(v ...any) {
	p.log.Error(v...)
}
