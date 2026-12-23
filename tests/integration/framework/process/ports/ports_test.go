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

package ports

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePortRange(t *testing.T) {
	floor, err := parsePortRange([]byte("32768\t60999\n"))
	require.NoError(t, err)
	assert.Equal(t, 32768, floor)

	for _, in := range []string{"", "32768", "abc\t60999\n"} {
		_, err = parsePortRange([]byte(in))
		require.Error(t, err, in)
	}
}

func TestEphemeralCeil(t *testing.T) {
	assert.Equal(t, 16384, ephemeralCeil(16384, nil))
	assert.Equal(t, 32768, ephemeralCeil(32768, nil))
	assert.Equal(t, 49000, ephemeralCeil(49152, nil))
	assert.Equal(t, 49000, ephemeralCeil(1024, nil))
	assert.Equal(t, 49000, ephemeralCeil(0, errors.New("no sysctl")))
}

func TestPortsCeil(t *testing.T) {
	assert.Less(t, portsBase(), portsCeil)
}

func TestFreeWaitsForInFlightFork(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("children are forked on linux and darwin only")
	}

	p := Reserve(t, 1)

	// Holding ForkLock stands in for a fork in flight, whose child holds a
	// copy of the reserved listener until it has exec'd.
	syscall.ForkLock.Lock()
	start := time.Now()
	go func() {
		time.Sleep(time.Millisecond * 200)
		syscall.ForkLock.Unlock()
	}()

	p.Free(t)
	assert.GreaterOrEqual(t, time.Since(start), time.Millisecond*200)
}

func TestFreeWaitsForExecingChild(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("children are forked on linux and darwin only")
	}

	p := Reserve(t, 1)
	port := p.Port(t)

	// A duplicate of the reserved listener stands in for the copy a child
	// holds until its exec has finished, after it released ForkLock.
	dup, err := resvP[p.start].ln.(*net.TCPListener).File()
	require.NoError(t, err)
	start := time.Now()
	go func() {
		time.Sleep(time.Millisecond * 200)
		dup.Close()
	}()

	p.Free(t)
	assert.GreaterOrEqual(t, time.Since(start), time.Millisecond*200)

	ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	require.NoError(t, err)
	require.NoError(t, ln.Close())
}

// otherBinaryEnv names the file to which TestOtherBinaryReserves, run as
// another test binary, writes the ports it reserved.
const otherBinaryEnv = "DAPR_TEST_PORTS_OTHER_BINARY"

func TestReserveSkipsPortFreedByOtherBinary(t *testing.T) {
	if os.Getenv(otherBinaryEnv) != "" {
		t.Skip("this process is the other binary")
	}
	if runtime.GOOS != "linux" {
		t.Skip("test binaries claim their ports on linux only")
	}

	p := Reserve(t, 1)
	port := p.Port(t)
	// What a process's Run does just before it starts the process.
	p.Free(t)

	// Another run of the tests on the same host starts probing where this
	// one did, and finds the port free until the process has bound it.
	out := filepath.Join(t.TempDir(), "reserved")
	//nolint:gosec
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOtherBinaryReserves$")
	cmd.Env = append(os.Environ(), otherBinaryEnv+"="+out)
	b, err := cmd.CombinedOutput()
	require.NoError(t, err, string(b))

	b, err = os.ReadFile(out)
	require.NoError(t, err)
	reserved := strings.Fields(string(b))
	require.NotEmpty(t, reserved)
	assert.False(t, slices.Contains(reserved, strconv.Itoa(port)),
		"another test binary reserved port %d, which this one had freed for its process", port)
}

// TestOtherBinaryReserves is run by TestReserveSkipsPortFreedByOtherBinary as
// another test binary.
func TestOtherBinaryReserves(t *testing.T) {
	out := os.Getenv(otherBinaryEnv)
	if out == "" {
		t.Skip("run by TestReserveSkipsPortFreedByOtherBinary")
	}

	Reserve(t, 1)

	lock.Lock()
	defer lock.Unlock()
	var b strings.Builder
	for _, r := range resvP {
		b.WriteString(strconv.Itoa(r.port) + "\n")
	}
	require.NoError(t, os.WriteFile(out, []byte(b.String()), 0o600))
}

// tinyRangeEnv makes TestRefillInTinyRange, run as a separate test binary,
// refill from a range with fewer ports than a refill needs.
const tinyRangeEnv = "DAPR_TEST_PORTS_TINY_RANGE"

func TestRefillFailsWhenNoPortIsFree(t *testing.T) {
	if os.Getenv(tinyRangeEnv) != "" {
		t.Skip("this process is the separate test binary")
	}

	// A separate test binary has an empty pool, so refill takes the free
	// ports of the range before it runs out.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	//nolint:gosec
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRefillInTinyRange$", "-test.v")
	cmd.Env = append(os.Environ(), tinyRangeEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "refill did not return:\n%s", out)
	require.NoError(t, err, string(out))
}

// TestRefillInTinyRange is run by TestRefillFailsWhenNoPortIsFree as a
// separate test binary.
func TestRefillInTinyRange(t *testing.T) {
	if os.Getenv(tinyRangeEnv) == "" {
		t.Skip("run by TestRefillFailsWhenNoPortIsFree")
	}

	// Open and close a listener first, so that the descriptors of the network
	// poller exist before they are counted.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, ln.Close())

	lock.Lock()
	defer lock.Unlock()
	// A range with fewer ports than a refill needs, for root as for any other
	// user: for root, portsBase is derived from portsCeil, so it is pinned.
	portsBase = func() int { return 1024 }
	portsCeil, last = 1024+blockSize/2, 1024
	require.Less(t, portsCeil-portsBase(), blockSize)
	fds := openFDs(t)

	err = refill()
	require.ErrorContains(t, err, "no free port")
	t.Log(err)

	// The ports it took on the way are released.
	assert.Empty(t, resvP)
	assert.Equal(t, fds, openFDs(t))
}

// openFDs counts the open file descriptors of this process, on linux, and
// returns 0 elsewhere.
func openFDs(t *testing.T) int {
	t.Helper()
	if runtime.GOOS != "linux" {
		return 0
	}
	fds, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	return len(fds)
}

func TestRefillReachesTopOfRange(t *testing.T) {
	lock.Lock()
	defer lock.Unlock()

	oldBase, oldCeil, oldLast := portsBase, portsCeil, last
	defer func() { portsBase, portsCeil, last = oldBase, oldCeil, oldLast }()

	// A range of 150 ports whose only free ports are its top 100, as many as
	// a refill needs.
	const taken = 50
	base := freeTop(t, oldCeil, taken, blockSize)
	for port := base; port < base+taken; port++ {
		if ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port)); err == nil {
			defer ln.Close()
		}
	}
	portsBase = func() int { return base }
	portsCeil, last = base+taken+blockSize, base

	n := len(resvP)
	err := refill()
	got := len(resvP) - n
	for _, r := range resvP[n:] {
		r.ln.Close()
		if r.claim != nil {
			r.claim.Close()
		}
	}
	resvP = resvP[:n]

	require.NoError(t, err)
	assert.Equal(t, blockSize, got)
}

// freeTop returns a base below ceil whose ports base+below to
// base+below+free-1 can all be reserved now.
func freeTop(t *testing.T, ceil, below, free int) int {
	t.Helper()
	for base := ceil - below - free; base > portsBase()+below+free; base -= below + free {
		ok := true
		for port := base + below; ok && port < base+below+free; port++ {
			r, err := reservePort(port)
			if ok = err == nil; ok {
				r.ln.Close()
				if r.claim != nil {
					r.claim.Close()
				}
			}
		}
		if ok {
			return base
		}
	}
	t.Skip("no range with enough free ports below the ceiling")
	return 0
}
