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

package ports

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework/iowriter"
)

var (
	lock     sync.Mutex
	resvPLen int
	resvPIx  int
	last     = portsBase()
	resvP    []*reservedPort
	// recentlyFreed records when Free released each port. A process binds
	// its ports only after Free, so a probe that has wrapped around must not
	// take one before that process has had the chance to.
	recentlyFreed = map[int]time.Time{}
)

const freedGrace = 30 * time.Second

// portsBase returns the starting port for reservation probing. A test binary
// re-executed inside an unshare user namespace (where our mapped euid is 0)
// probes the top fifth of the range to avoid colliding with the parent
// process's reservations on the lower port range. A variable, so that a test
// can pin it.
var portsBase = func() int {
	if os.Geteuid() == 0 {
		return portsCeil - portsCeil/5
	}
	return 1024
}

// blockSize is how many ports a refill adds to the pool. Each pooled port
// holds a listener and, on Linux, a claim, so the pool of at most
// blockSize+19 ports uses at most 238 file descriptors: a quarter of a 1024
// limit, the rest left to the test binary.
const blockSize = 100

// portsCeil is the exclusive upper bound for reservation probing: the first
// port of the OS ephemeral range, capped at maxPortsCeil. Probing only below
// that range keeps held-open reserved listeners off ports the kernel assigns
// for outbound dials (exhausting that pool surfaces as EADDRNOTAVAIL, "can't
// assign requested address"), and stops the kernel from handing a port that
// Free just released to an outbound dial as its source port before the
// process that reserved it binds it ("bind: address already in use"). The
// macOS CI job lowers the range to start at 16384, and Linux defaults to
// 32768.
var portsCeil = ephemeralCeil(ephemeralFloor())

const maxPortsCeil = 49000

func ephemeralCeil(floor int, err error) int {
	if err != nil || floor < 8192 {
		fmt.Fprintf(os.Stderr, "ports: cannot use OS ephemeral port floor %d (err: %v), reserving below %d\n", floor, err, maxPortsCeil)
		return maxPortsCeil
	}
	return min(floor, maxPortsCeil)
}

// parsePortRange returns the first port of a Linux ip_local_port_range value.
func parsePortRange(b []byte) (int, error) {
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return 0, fmt.Errorf("unexpected port range %q", b)
	}
	return strconv.Atoi(f[0])
}

// Ports reserves network ports, and then frees them when the test is ready to
// run so a  process can bind to them at runtime.
type Ports struct {
	idx   int
	start int
	end   int
	freed atomic.Bool
}

type reservedPort struct {
	ln   net.Listener
	port int
	// claim keeps other test binaries off the port until the test that
	// reserved it has finished. It is nil where there is none (see claimPort).
	claim io.Closer
}

func Reserve(t *testing.T, count int) *Ports {
	t.Helper()

	lock.Lock()
	defer lock.Unlock()

	require.GreaterOrEqual(t, count, 1)
	require.LessOrEqual(t, count, 20)

	resvPLen -= count
	if count > resvPLen || resvPLen < 20 {
		iowriter.Eventf(t, "reserving %d more ports", blockSize)
		if err := refill(); err != nil {
			resvPLen += count
			require.NoError(t, err, "cannot reserve ports")
		}
		resvPLen += blockSize
	}

	p := &Ports{
		idx:   resvPIx,
		start: resvPIx,
		end:   resvPIx + count,
	}
	resvPIx += count

	// Registered before the test's processes are, so it runs after they have
	// been stopped.
	t.Cleanup(func() {
		p.Free(t)
		p.unclaim()
	})

	return p
}

// refill adds blockSize ports to the pool, and skips the ports that are taken.
// It releases the ports it added and fails on any other error, such as running
// out of file descriptors, which would come back for every port, and once it
// has tried as many ports as the range holds without finding enough.
func refill() error {
	n := len(resvP)
	fail := func(err error) error {
		for _, r := range resvP[n:] {
			r.ln.Close()
			if r.claim != nil {
				r.claim.Close()
			}
		}
		resvP = resvP[:n]
		return err
	}
	for i, tried := 0, 0; i < blockSize; i, tried = i+1, tried+1 {
		if tried > portsCeil-portsBase() {
			return fail(fmt.Errorf("no free port: found %d of %d after trying %d ports from %d to %d; the others are in use, claimed by another test binary, or freed less than %s ago",
				i, blockSize, tried, portsBase(), portsCeil-1, freedGrace))
		}
		last++
		if last+i >= portsCeil {
			last = portsBase()
		}
		if freedAt, ok := recentlyFreed[last]; ok {
			if time.Since(freedAt) < freedGrace {
				i--
				continue
			}
			delete(recentlyFreed, last)
		}
		r, err := reservePort(last)
		if isTaken(err) {
			i--
			continue
		}
		if err != nil {
			return fail(err)
		}
		resvP = append(resvP, r)
	}
	return nil
}

// reservePort claims port and holds a listener on it.
func reservePort(port int) (*reservedPort, error) {
	claim, err := claimPort(port)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		if claim != nil {
			claim.Close()
		}
		return nil, err
	}
	return &reservedPort{ln: ln, port: port, claim: claim}, nil
}

// claimPort claims port for this test binary, and fails with EADDRINUSE if
// another test binary in the same network namespace holds a claim on it.
// Without it, a binary probing for ports takes one that another binary has
// freed for its process to bind, before the process has bound it:
// recentlyFreed covers a binary's own probes only, and every binary starts
// probing at the same port. That happens wherever several test runs share a
// network, such as sessions on one machine. The claim is an abstract unix
// socket, which belongs to the network namespace as the port does; a lock file
// would not be seen by sandboxes that each have their own /tmp. Linux only:
// other systems have no abstract sockets, and their CI jobs run one test
// binary.
func claimPort(port int) (io.Closer, error) {
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	return net.Listen("unix", "@dapr-integration-tests-port-"+strconv.Itoa(port))
}

// unclaim lets other test binaries reserve the ports again.
func (p *Ports) unclaim() {
	lock.Lock()
	defer lock.Unlock()
	for i := p.start; i < p.end; i++ {
		if resvP[i].claim != nil {
			resvP[i].claim.Close()
		}
	}
}

func (p *Ports) Port(t *testing.T) int {
	t.Helper()

	lock.Lock()
	defer func() {
		p.idx++
		lock.Unlock()
	}()

	require.Less(t, p.idx, p.end, "request for more ports than reserved")

	return resvP[p.idx].port
}

func (p *Ports) Listener(t *testing.T) net.Listener {
	t.Helper()

	lock.Lock()
	defer func() {
		p.idx++
		lock.Unlock()
	}()

	require.Less(t, p.idx, p.end, "request for more ports than reserved")

	return resvP[p.idx].ln
}

func (p *Ports) Free(t *testing.T) {
	t.Helper()
	if !p.freed.CompareAndSwap(false, true) {
		return
	}

	freed := make([]int, 0, p.end-p.start)
	func() {
		lock.Lock()
		defer lock.Unlock()
		for i := p.start; i < p.end; i++ {
			err := resvP[i].ln.Close()
			if !errors.Is(err, net.ErrClosed) {
				require.NoError(t, err)
			}
			recentlyFreed[resvP[i].port] = time.Now()
			freed = append(freed, resvP[i].port)
		}
	}()

	// A child forked by any test while the listeners were open holds copies
	// of them until its exec has closed them, and the process the ports go to
	// cannot bind them until then. On darwin fork returns, and ForkLock is
	// released, before the child execs, so only this wait covers it.
	for _, port := range freed {
		waitBindable(port)
	}
}

// waitBindable waits, for up to 2s, until port can be bound.
func waitBindable(port int) {
	for end := time.Now().Add(2 * time.Second); !bindable(port) && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
}

func (p *Ports) Run(t *testing.T, _ context.Context) {
	t.Helper()
	p.Free(t)
}

func (p *Ports) Cleanup(t *testing.T) {
	p.Free(t)
}
