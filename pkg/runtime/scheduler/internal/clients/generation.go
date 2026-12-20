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

package clients

import (
	"context"
	"slices"
	"sync"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
)

// generation is one immutable set of scheduler clients. Borrowers taken via
// Next hold a reference on the generation they borrowed from, so a Reload can
// swap in a new generation without waiting for (possibly hung) in-flight
// calls against the old one.
type generation struct {
	// addresses holds the scheduler address of each client.
	addresses []string
	clients   []schedulerv1pb.SchedulerClient
	closeFns  []context.CancelFunc
	wg        sync.WaitGroup
}

func (g *generation) add(address string, cl schedulerv1pb.SchedulerClient, closeFn context.CancelFunc) {
	g.addresses = append(g.addresses, address)
	g.clients = append(g.clients, cl)
	g.closeFns = append(g.closeFns, closeFn)
}

// get returns the client and connection of address, if g has one.
func (g *generation) get(address string) (schedulerv1pb.SchedulerClient, context.CancelFunc, bool) {
	if g == nil {
		return nil, nil, false
	}
	i := slices.Index(g.addresses, address)
	if i < 0 {
		return nil, nil, false
	}
	return g.clients[i], g.closeFns[i], true
}

// close force-closes the generation's connections that next did not take
// over first, aborting any in-flight RPCs on them (a scheduler that died
// mid-shutdown can hold streams open and ACK keepalives without ever
// answering, so waiting for borrowers before closing can block forever), then
// waits for borrowers to release.
func (g *generation) close(next *generation) {
	var wg sync.WaitGroup
	for i, closeFn := range g.closeFns {
		if slices.Contains(next.clients, g.clients[i]) {
			continue
		}
		wg.Go(func() {
			closeFn()
		})
	}
	wg.Wait()
	g.wg.Wait()
}
