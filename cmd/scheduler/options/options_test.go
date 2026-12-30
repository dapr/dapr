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

package options

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/utils"
)

func TestNew(t *testing.T) {
	t.Run("don't error if only using defaults", func(t *testing.T) {
		_, err := New([]string{})
		require.NoError(t, err)
	})

	t.Run("error when kubeconfig is set and using defaults", func(t *testing.T) {
		_, err := New([]string{
			"--kubeconfig=" + t.TempDir(),
		})
		require.Error(t, err)
	})

	t.Run("don't error when mode set to kubernetes", func(t *testing.T) {
		_, err := New([]string{
			"--mode=kubernetes",
		})
		require.NoError(t, err)
	})

	t.Run("error when mode set to standalone and kubeconfig is set", func(t *testing.T) {
		_, err := New([]string{
			"--mode=standalone",
			"--kubeconfig=" + t.TempDir(),
		})
		require.Error(t, err)
	})

	t.Run("don't error when mode set to kubernetes and kubeconfig is set", func(t *testing.T) {
		_, err := New([]string{
			"--mode=kubernetes",
			"--kubeconfig=" + t.TempDir(),
		})
		require.NoError(t, err)
	})

	t.Run("placement is disabled by default", func(t *testing.T) {
		opts, err := New([]string{})
		require.NoError(t, err)
		require.False(t, opts.PlacementEnabled)
	})

	t.Run("etcd keeps 10000 revisions by default", func(t *testing.T) {
		opts, err := New([]string{})
		require.NoError(t, err)
		require.Equal(t, "revision", opts.EtcdCompactionMode)
		require.Equal(t, "10000", opts.EtcdCompactionRetention)
	})

	t.Run("placement-enabled sets PlacementEnabled", func(t *testing.T) {
		opts, err := New([]string{
			"--placement-enabled=true",
		})
		require.NoError(t, err)
		require.True(t, opts.PlacementEnabled)
	})
}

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
			},
			expected: "127.0.0.1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(utils.ControlPlaneListenAddrEnvVar, tc.env)

			opts, err := New(tc.args)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, opts.ListenAddress)
			assert.Equal(t, tc.expected, opts.HealthzListenAddress)
			assert.Equal(t, tc.expected, opts.Metrics.ListenAddress())
		})
	}
}

func TestMetricsListenAddress(t *testing.T) {
	t.Setenv(utils.ControlPlaneListenAddrEnvVar, "0.0.0.0")

	opts, err := New([]string{"--listen-address=127.0.0.1"})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", opts.Metrics.ListenAddress())

	opts, err = New([]string{"--listen-address=127.0.0.1", "--metrics-listen-address=0.0.0.0"})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", opts.ListenAddress)
	assert.Equal(t, "0.0.0.0", opts.Metrics.ListenAddress())
}
