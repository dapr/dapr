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

package clients

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/client"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.scheduler.clients")

// Options contains the configuration options for the Scheduler clients.
type Options struct {
	Security security.Handler
}

// Clients builds Scheduler clients and provides those clients in a round-robin
// fashion.
type Clients struct {
	security security.Handler

	gen          *generation
	lastUsedIdx  atomic.Uint64
	currentAddrs []string

	disabled chan struct{}
	lock     sync.RWMutex
	hasInit  chan struct{}
}

func New(opts Options) *Clients {
	return &Clients{
		security: opts.Security,
		hasInit:  make(chan struct{}),
		disabled: make(chan struct{}),
	}
}

func (c *Clients) Disable() {
	close(c.disabled)
}

// Reload swaps in the new address set atomically. The connection to an
// address that stays is kept, with the calls in flight on it: aborting a
// ScheduleJob the scheduler goes on to commit makes the caller schedule the
// same work again. Only new addresses are dialed. Reload never blocks on
// borrowers of the previous generation: the connections to the addresses that
// left are closed asynchronously, which aborts any RPCs still hung against
// dead schedulers. On dial failure the current (working) generation is
// preserved.
//
// Reload must not be called concurrently: it reads the current generation
// before it swaps in the new one, so two calls would take over connections
// of the same generation, and one could close a connection the other kept.
// Only WatchHosts.Run calls it, from one goroutine.
func (c *Clients) Reload(ctx context.Context, addresses []string) error {
	c.lock.RLock()
	old := c.gen
	c.lock.RUnlock()

	newGen := &generation{
		addresses: make([]string, 0, len(addresses)),
		clients:   make([]schedulerv1pb.SchedulerClient, 0, len(addresses)),
		closeFns:  make([]context.CancelFunc, 0, len(addresses)),
	}

	var dialed []context.CancelFunc
	for _, address := range addresses {
		if cl, closeFn, ok := old.get(address); ok {
			log.Debugf("Keeping the connection to Scheduler at address: %s", address)
			newGen.add(address, cl, closeFn)
			continue
		}

		log.Debugf("Attempting to connect to Scheduler at address: %s", address)

		cl, closeFn, err := client.New(ctx, address, c.security)
		if err != nil {
			for _, fn := range dialed {
				fn()
			}
			return errors.New("scheduler client not initialized for address " + address + ": " + err.Error())
		}

		log.Infof("Scheduler client initialized for address: %s", address)

		newGen.add(address, cl, closeFn)
		dialed = append(dialed, closeFn)
	}

	if len(newGen.clients) > 0 {
		log.Info("Scheduler clients initialized")
	}

	c.lock.Lock()
	c.gen = newGen
	c.currentAddrs = addresses

	select {
	case <-c.hasInit:
	default:
		close(c.hasInit)
	}
	c.lock.Unlock()

	if old != nil {
		go old.close(newGen)
	}

	return nil
}

// Next returns the next client in a round-robin manner.
func (c *Clients) Next(ctx context.Context) (schedulerv1pb.SchedulerClient, context.CancelFunc, error) {
	select {
	case <-c.hasInit:
	case <-c.disabled:
		return nil, nil, errors.New("scheduler clients are disabled")
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}

	c.lock.RLock()
	defer c.lock.RUnlock()

	gen := c.gen
	if gen == nil || len(gen.clients) == 0 {
		return nil, nil, errors.New("no scheduler client initialized")
	}

	gen.wg.Add(1)
	//nolint:gosec
	return gen.clients[int(c.lastUsedIdx.Add(1))%len(gen.clients)], gen.wg.Done, nil
}

func (c *Clients) Addresses() []string {
	c.lock.RLock()
	defer c.lock.RUnlock()

	return c.currentAddrs
}
