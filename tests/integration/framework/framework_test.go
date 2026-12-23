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

package framework

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const stuckCleanupEnv = "DAPR_FRAMEWORK_TEST_STUCK_CLEANUP"

// blocked is a process whose Cleanup blocks until released.
type blocked struct {
	started  chan struct{}
	release  chan struct{}
	returned chan struct{}
	// fail makes Cleanup fail the test once released.
	fail bool
}

func newBlocked(fail bool) *blocked {
	return &blocked{
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		returned: make(chan struct{}),
		fail:     fail,
	}
}

func (b *blocked) Run(*testing.T, context.Context) {}

func (b *blocked) Cleanup(t *testing.T) {
	defer close(b.returned)
	close(b.started)
	<-b.release
	if b.fail {
		t.Error("failing after the test has completed")
	}
}

func Test_cleanup(t *testing.T) {
	t.Run("a cleanup which takes a while is waited for", func(t *testing.T) {
		proc := newBlocked(false)

		done := make(chan struct{})
		go func() {
			defer close(done)
			cleanup(t, proc, time.Minute)
		}()

		<-proc.started
		select {
		case <-done:
			require.Fail(t, "cleanup returned before the process was cleaned up")
		default:
		}

		close(proc.release)
		<-done

		select {
		case <-proc.returned:
		default:
			require.Fail(t, "cleanup returned before the process was cleaned up")
		}
	})

	t.Run("a stuck cleanup fails only its own test", func(t *testing.T) {
		//nolint:gosec
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^Test_stuckCleanup$", "-test.v")
		cmd.Env = append(os.Environ(), stuckCleanupEnv+"=1")

		start := time.Now()
		out, err := cmd.CombinedOutput()
		require.Error(t, err, "%s", out)
		assert.Less(t, time.Since(start), 10*time.Second)

		assert.Contains(t, string(out), "--- FAIL: Test_stuckCleanup/stuck")
		assert.Contains(t, string(out), "cleanup of process *framework.blocked did not return within 100ms")
		assert.Contains(t, string(out), "framework.(*blocked).Cleanup")
		assert.Contains(t, string(out), "--- PASS: Test_stuckCleanup/next")
		assert.NotContains(t, string(out), "panic:")
	})
}

// Test_stuckCleanup is run by Test_cleanup in a process of its own, since it
// is meant to fail.
func Test_stuckCleanup(t *testing.T) {
	if os.Getenv(stuckCleanupEnv) == "" {
		t.Skip("only run by Test_cleanup")
	}

	proc := newBlocked(true)

	t.Run("stuck", func(t *testing.T) {
		var o options
		WithProcesses(proc)(&o)
		t.Cleanup(func() { cleanup(t, o.procs[0], 100*time.Millisecond) })
	})

	// The abandoned cleanup failing a test which has completed must not bring
	// down the tests which follow.
	t.Run("next", func(t *testing.T) {
		close(proc.release)
		<-proc.returned
		time.Sleep(100 * time.Millisecond)
	})
}
