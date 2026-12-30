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

package options

import (
	"flag"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/dapr/dapr/utils"
)

func TestListenAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		env      string
		args     []string
		expected string
	}{
		"localhost by default": {
			expected: "localhost",
		},
		"environment variable": {
			env:      "0.0.0.0",
			expected: "0.0.0.0",
		},
		"flags override the environment variable": {
			env: "0.0.0.0",
			args: []string{
				"--listen-address=127.0.0.1",
				"--healthz-listen-address=127.0.0.1",
				"--metrics-listen-address=127.0.0.1",
				"--webhook-server-listen-address=127.0.0.1",
			},
			expected: "127.0.0.1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(utils.ControlPlaneListenAddrEnvVar, tc.env)

			// The operator parses the flags of the process.
			args, commandLine := os.Args, flag.CommandLine
			t.Cleanup(func() { os.Args, flag.CommandLine = args, commandLine })
			os.Args = append([]string{"operator"}, tc.args...)
			flag.CommandLine = flag.NewFlagSet("operator", flag.PanicOnError)

			opts := New()
			assert.Equal(t, tc.expected, opts.APIListenAddress)
			assert.Equal(t, tc.expected, opts.HealthzListenAddress)
			assert.Equal(t, tc.expected, opts.WebhookServerListenAddress)
			assert.Equal(t, tc.expected, opts.Metrics.ListenAddress())
		})
	}
}
