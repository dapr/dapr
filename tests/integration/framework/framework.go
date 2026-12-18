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

package framework

import (
	"context"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dapr/dapr/tests/integration/framework/iowriter"
	"github.com/dapr/dapr/tests/integration/framework/process"
	"github.com/dapr/dapr/tests/integration/framework/process/once"
)

// cleanupTimeout is how long a single process may take to clean up before its
// test is failed. It equals the budget of a whole test case: a child process
// is killed when that budget runs out, so only a cleanup which is truly stuck
// can still be running this long after it started.
const cleanupTimeout = 45 * time.Second

var inGHAction = false

func init() {
	if v, ok := os.LookupEnv("GITHUB_ACTIONS"); ok && v == "true" {
		inGHAction = true
	}
}

func Run(t *testing.T, ctx context.Context, opts ...Option) {
	t.Helper()

	o := options{}
	for _, opt := range opts {
		opt(&o)
	}

	if o.ioIntensive && inGHAction {
		t.Skip("skipping io-intensive test in GH Action environment")
	}

	iowriter.Eventf(t, "starting %d processes", len(o.procs))

	for i, proc := range o.procs {
		proc.Run(t, ctx)
		t.Cleanup(func() { cleanup(t, o.procs[i], cleanupTimeout) })
	}
}

// cleanup cleans up proc, failing the test rather than blocking forever if it
// does not return within timeout. A stuck cleanup is left behind on its own
// goroutine so that the rest of the suite can carry on.
func cleanup(t *testing.T, proc process.Interface, timeout time.Duration) {
	t.Helper()

	var abandoned atomic.Bool
	header := make(chan string, 1)
	done := make(chan struct{})

	go func() {
		defer close(done)
		// Once abandoned, the cleanup may outlive its test, where a failed
		// assertion panics. That must not take the whole suite down.
		defer func() {
			if abandoned.Load() {
				_ = recover()
			}
		}()

		buf := make([]byte, 64)
		buf = buf[:runtime.Stack(buf, false)]
		id, _, _ := strings.Cut(string(buf), "[")
		header <- id

		proc.Cleanup(t)
	}()

	select {
	case <-done:
	case <-time.After(timeout):
		abandoned.Store(true)
		t.Errorf("cleanup of process %s did not return within %s, abandoning it:\n%s",
			once.Name(proc), timeout, goroutineStack(<-header))
	}
}

// goroutineStack returns the stack of the goroutine whose dump starts with
// header, in the form "goroutine 123 ".
func goroutineStack(header string) string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}

	for g := range strings.SplitSeq(string(buf), "\n\n") {
		if strings.HasPrefix(g, header) {
			return g
		}
	}

	return "stack of " + header + "not found"
}
