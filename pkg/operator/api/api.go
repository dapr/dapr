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
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	componentsapi "github.com/dapr/dapr/pkg/apis/components/v1alpha1"
	configurationapi "github.com/dapr/dapr/pkg/apis/configuration/v1alpha1"
	httpendpointsapi "github.com/dapr/dapr/pkg/apis/httpEndpoint/v1alpha1"
	mcpserverapi "github.com/dapr/dapr/pkg/apis/mcpserver/v1alpha1"
	resiliencyapi "github.com/dapr/dapr/pkg/apis/resiliency/v1alpha1"
	subapi "github.com/dapr/dapr/pkg/apis/subscriptions/v2alpha1"
	wfaclapi "github.com/dapr/dapr/pkg/apis/workflowaccesspolicy/v1alpha1"
	"github.com/dapr/dapr/pkg/operator/api/informer"
	operatorv1pb "github.com/dapr/dapr/pkg/proto/operator/v1"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/dapr/utils"
	"github.com/dapr/kit/concurrency"
	"github.com/dapr/kit/logger"
)

const (
	APIVersionV1alpha1    = "dapr.io/v1alpha1"
	APIVersionV2alpha1    = "dapr.io/v2alpha1"
	kubernetesSecretStore = "kubernetes"
)

var log = logger.NewLogger("dapr.operator.api")

type Options struct {
	Client    client.Client
	Cache     cache.Cache
	PodReader client.Reader
	// PodAPIReader reads pods directly from the API server, bypassing the
	// cache. Used when a connecting app's pod is not yet in PodReader.
	PodAPIReader  client.Reader
	Security      security.Provider
	Port          int
	ListenAddress string
}

// Server runs the Dapr API server for components and configurations.
type Server interface {
	Run(context.Context) error
	Ready(context.Context) error
}

type apiServer struct {
	operatorv1pb.UnimplementedOperatorServer
	Client        client.Client
	podReader     client.Reader
	podAPIReader  client.Reader
	sec           security.Provider
	port          int
	listenAddress string

	compInformer       informer.Interface[componentsapi.Component]
	subInformer        informer.Interface[subapi.Subscription]
	endpointInformer   informer.Interface[httpendpointsapi.HTTPEndpoint]
	configInformer     informer.Interface[configurationapi.Configuration]
	resiliencyInformer informer.Interface[resiliencyapi.Resiliency]
	mcpServerInformer  informer.Interface[mcpserverapi.MCPServer]
	policyInformer     informer.Interface[wfaclapi.WorkflowAccessPolicy]

	readyCh chan struct{}
	running atomic.Bool
	closed  atomic.Bool
}

// NewAPIServer returns a new API server.
func NewAPIServer(opts Options) Server {
	// Fall back to the (cached) client when no dedicated pod reader is provided,
	// so the server is safe to construct without the metadata-only optimization.
	podReader := opts.PodReader
	if podReader == nil {
		podReader = opts.Client
	}

	return &apiServer{
		Client:       opts.Client,
		podReader:    podReader,
		podAPIReader: opts.PodAPIReader,
		compInformer: informer.New[componentsapi.Component](informer.Options{
			Cache: opts.Cache,
		}),
		subInformer: informer.New[subapi.Subscription](informer.Options{
			Cache: opts.Cache,
		}),
		endpointInformer: informer.New[httpendpointsapi.HTTPEndpoint](informer.Options{
			Cache: opts.Cache,
		}),
		mcpServerInformer: informer.New[mcpserverapi.MCPServer](informer.Options{
			Cache: opts.Cache,
		}),
		configInformer: informer.New[configurationapi.Configuration](informer.Options{
			Cache: opts.Cache,
		}),
		resiliencyInformer: informer.New[resiliencyapi.Resiliency](informer.Options{
			Cache: opts.Cache,
		}),
		policyInformer: informer.New[wfaclapi.WorkflowAccessPolicy](informer.Options{
			Cache: opts.Cache,
		}),
		sec:           opts.Security,
		port:          opts.Port,
		listenAddress: opts.ListenAddress,
		readyCh:       make(chan struct{}),
	}
}

// Run starts a new gRPC server.
func (a *apiServer) Run(ctx context.Context) error {
	if !a.running.CompareAndSwap(false, true) {
		return errors.New("api server already running")
	}

	log.Infof("Starting gRPC server on %s", utils.JoinListenAddress(a.listenAddress, a.port))

	sec, err := a.sec.Handler(ctx)
	if err != nil {
		return err
	}

	s := grpc.NewServer(sec.GRPCServerOptionMTLS())
	operatorv1pb.RegisterOperatorServer(s, a)

	lis, err := net.Listen("tcp", utils.JoinListenAddress(a.listenAddress, a.port))
	if err != nil {
		return fmt.Errorf("error starting tcp listener: %w", err)
	}
	close(a.readyCh)

	return concurrency.NewRunnerManager(
		a.compInformer.Run,
		a.subInformer.Run,
		a.endpointInformer.Run,
		a.mcpServerInformer.Run,
		a.configInformer.Run,
		a.resiliencyInformer.Run,
		a.policyInformer.Run,
		func(ctx context.Context) error {
			if err := s.Serve(lis); err != nil {
				return fmt.Errorf("gRPC server error: %w", err)
			}
			return nil
		},
		func(ctx context.Context) error {
			// Block until context is done
			<-ctx.Done()
			a.closed.Store(true)
			// Stop gracefully, but fall back to a forceful stop if a streaming
			// handler does not return promptly, so shutdown cannot hang.
			done := make(chan struct{})
			go func() {
				s.GracefulStop()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				s.Stop()
				<-done
			}
			return nil
		},
	).Run(ctx)
}

func (a *apiServer) Ready(ctx context.Context) error {
	select {
	case <-a.readyCh:
		return nil
	case <-ctx.Done():
		return errors.New("timeout waiting for api server to be ready")
	}
}
