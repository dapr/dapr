/*
Copyright 2026 The Dapr Authors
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

package client

import (
	"context"
	"encoding/json"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dapr/dapr/pkg/operator/api/informer"
	"github.com/dapr/dapr/pkg/operator/api/loops"
	"github.com/dapr/dapr/pkg/operator/api/loops/sender"
	"github.com/dapr/dapr/pkg/operator/api/loops/stream"
	operatorv1pb "github.com/dapr/dapr/pkg/proto/operator/v1"
	"github.com/dapr/dapr/pkg/runtime/meta"
	"github.com/dapr/kit/concurrency"
	"github.com/dapr/kit/events/loop"
	"github.com/dapr/kit/logger"
)

var (
	log              = logger.NewLogger("dapr.operator.api.loops.client")
	LoopFactoryCache = loop.New[loops.EventClient](16)
)

type Options[T meta.Resource] struct {
	EventCh        <-chan *informer.Event[T]
	CancelWatch    context.CancelFunc
	Stream         sender.Interface
	Namespace      string
	KubeClient     client.Client
	ProcessSecrets func(context.Context, *T, string, client.Client) error
	// Filter, when set, drops any event for which it returns false before it is
	// enqueued or streamed. Used to forward only the resources that belong to the
	// connecting app.
	Filter func(T) bool
}

type Client[T meta.Resource] struct {
	eventCh        <-chan *informer.Event[T]
	cancelWatch    context.CancelFunc
	namespace      string
	kubeClient     client.Client
	processSecrets func(context.Context, *T, string, client.Client) error
	filter         func(T) bool

	loop       loop.Interface[loops.EventClient]
	streamLoop loop.Interface[loops.EventStream]
}

func New[T meta.Resource](opts Options[T]) *Client[T] {
	c := &Client[T]{
		eventCh:        opts.EventCh,
		cancelWatch:    opts.CancelWatch,
		namespace:      opts.Namespace,
		kubeClient:     opts.KubeClient,
		processSecrets: opts.ProcessSecrets,
		filter:         opts.Filter,
		streamLoop: stream.New(stream.Options{
			Stream: opts.Stream,
		}),
	}
	c.loop = LoopFactoryCache.NewLoop(c)
	return c
}

func (c *Client[T]) Run(ctx context.Context) error {
	return concurrency.NewRunnerManager(
		c.watchEvents,
		c.streamLoop.Run,
		c.loop.Run,
	).Run(ctx)
}

func (c *Client[T]) CacheLoop() {
	LoopFactoryCache.CacheLoop(c.loop)
}

func (c *Client[T]) watchEvents(ctx context.Context) error {
	defer c.cancelWatch()

	for {
		select {
		case <-ctx.Done():
			c.loop.Close(&loops.Shutdown{Error: ctx.Err()})
			return nil
		case event, ok := <-c.eventCh:
			if !ok {
				c.loop.Close(&loops.Shutdown{})
				return nil
			}
			if c.filter != nil && !c.filter(event.Manifest) {
				continue
			}
			c.loop.Enqueue(&loops.ResourceUpdate[T]{
				Resource:  event.Manifest,
				EventType: event.Type,
			})
		}
	}
}

func (c *Client[T]) Handle(ctx context.Context, event loops.EventClient) error {
	switch e := event.(type) {
	case *loops.ResourceUpdate[T]:
		return c.handleResourceUpdate(ctx, e)
	case *loops.Shutdown:
		c.handleShutdown(e)
	default:
		panic(fmt.Sprintf("unknown client event type: %T", e))
	}

	return nil
}

func (c *Client[T]) handleResourceUpdate(ctx context.Context, e *loops.ResourceUpdate[T]) error {
	r := e.Resource
	if r.GetNamespace() != c.namespace {
		return nil
	}

	// A DELETED event only tells the sidecar which resource to close, and is
	// also what an app receives when it is removed from the resource's scopes.
	// Never resolve secrets for it.
	if c.processSecrets != nil && e.EventType != operatorv1pb.ResourceEventType_DELETED {
		// The manifest shares its metadata with the informer cache and every
		// other watcher of this resource, so resolve secrets into a deep copy.
		obj := r.ClientObject().DeepCopyObject()
		cp, ok := any(obj).(*T)
		if !ok {
			return fmt.Errorf("error copying %s %s in namespace %s: unexpected type %T",
				r.Kind(), r.GetName(), c.namespace, obj)
		}
		r = *cp

		if err := c.processSecrets(ctx, &r, c.namespace, c.kubeClient); err != nil {
			return fmt.Errorf("error processing %s %s secrets in namespace %s: %w",
				r.Kind(), r.GetName(), c.namespace, err)
		}
	}

	b, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("error serializing %s %s in namespace %s: %w",
			r.Kind(), r.GetName(), c.namespace, err)
	}

	c.streamLoop.Enqueue(&loops.StreamSend{
		Resource:  b,
		EventType: e.EventType,
	})

	log.Debugf("updated sidecar with %s %s %s in namespace %s", r.Kind(), e.EventType.String(), r.GetName(), c.namespace)
	return nil
}

func (c *Client[T]) handleShutdown(e *loops.Shutdown) {
	c.streamLoop.Close(&loops.Shutdown{Error: e.Error})
	stream.LoopFactory.CacheLoop(c.streamLoop)
}
