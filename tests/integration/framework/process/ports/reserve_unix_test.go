//go:build linux || darwin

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
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nofileEnv holds the file descriptor limit, and how many descriptors are in
// use already, under which TestReserveUnderNofileLimit, run as a separate test
// binary, reserves ports.
const nofileEnv = "DAPR_TEST_PORTS_NOFILE"

// reserveUnderNofileLimit runs Reserve in a separate test binary whose file
// descriptor limit is nofile, with inUse more descriptors open. A Reserve that
// does not return is stopped after 30s.
func reserveUnderNofileLimit(t *testing.T, nofile, inUse int) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	//nolint:gosec
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReserveUnderNofileLimit$", "-test.v")
	cmd.Env = append(os.Environ(), nofileEnv+"="+strconv.Itoa(nofile)+","+strconv.Itoa(inUse))
	out, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "Reserve did not return:\n%s", out)
	return string(out), err
}

func TestReserveFailsOnOtherErrors(t *testing.T) {
	if os.Getenv(nofileEnv) != "" {
		t.Skip("this process is the separate test binary")
	}

	// Too few file descriptors for a refill: every port after the first few
	// fails with EMFILE, which is no reason to try the next port.
	out, err := reserveUnderNofileLimit(t, 64, 0)
	require.Error(t, err, out)
	assert.Contains(t, out, "too many open files")
	assert.Contains(t, out, "cannot reserve ports")
}

func TestReserveFitsIn1024FileDescriptors(t *testing.T) {
	if os.Getenv(nofileEnv) != "" {
		t.Skip("this process is the separate test binary")
	}

	// Half of the limit stands in for the rest of the test binary.
	out, err := reserveUnderNofileLimit(t, 1024, 512)
	require.NoError(t, err, out)
}

// TestReserveUnderNofileLimit is run by reserveUnderNofileLimit as a separate
// test binary.
func TestReserveUnderNofileLimit(t *testing.T) {
	env := os.Getenv(nofileEnv)
	if env == "" {
		t.Skip("run by reserveUnderNofileLimit")
	}

	nofile, inUse, ok := strings.Cut(env, ",")
	require.True(t, ok, env)
	n, err := strconv.ParseUint(nofile, 10, 64)
	require.NoError(t, err)
	var rlim syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rlim))
	rlim.Cur = n
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &rlim))

	k, err := strconv.Atoi(inUse)
	require.NoError(t, err)
	for range k {
		f, err := os.Open(os.DevNull)
		require.NoError(t, err)
		t.Cleanup(func() { f.Close() })
	}

	Reserve(t, 1)
}
