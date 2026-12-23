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

package logging

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(file))
}

type file struct {
	daprd  *daprd.Daprd
	stdout *logline.LogLine
	path   string
}

func (f *file) Setup(t *testing.T) []framework.Option {
	f.path = filepath.Join(t.TempDir(), "dapr.log")
	f.stdout = logline.New(t, logline.WithStdoutLineContains("Starting Dapr Runtime"))
	f.daprd = daprd.New(t,
		daprd.WithLogFile(f.path),
		daprd.WithLogOutputs("stdout"),
		daprd.WithLogLineStdout(f.stdout),
	)
	return []framework.Option{framework.WithProcesses(f.stdout, f.daprd)}
}

func (f *file) Run(t *testing.T, ctx context.Context) {
	f.daprd.WaitUntilRunning(t, ctx)
	f.stdout.EventuallyFoundAll(t)
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		contents, err := os.ReadFile(f.path)
		if assert.NoError(t, err) {
			assert.Contains(t, string(contents), "Starting Dapr Runtime")
		}
	}, 10*time.Second, 50*time.Millisecond)
}

type invalidFile struct {
	daprd  *daprd.Daprd
	stdout *logline.LogLine
}

func init() {
	suite.Register(new(invalidFile))
}

func (f *invalidFile) Setup(t *testing.T) []framework.Option {
	f.stdout = logline.New(t, logline.WithStdoutLineContains("failed to open log file"))
	f.daprd = daprd.New(t,
		daprd.WithLogFile(filepath.Join(t.TempDir(), "missing", "dapr.log")),
		daprd.WithExit1(),
		daprd.WithLogLineStdout(f.stdout),
	)
	return []framework.Option{framework.WithProcesses(f.stdout, f.daprd)}
}

func (f *invalidFile) Run(t *testing.T, ctx context.Context) {
	f.stdout.EventuallyFoundAll(t)
	// The startup error must be reported rather than silently falling back to stdout.
	assert.True(t, strings.Contains(string(f.stdout.StdoutBuffer()), "failed to open log file"))
	f.daprd.WaitUntilExit(t, 15*time.Second)
}
