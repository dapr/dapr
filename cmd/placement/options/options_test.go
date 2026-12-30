/*
Copyright 2021 The Dapr Authors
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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/placement/peers"
	"github.com/dapr/dapr/utils"
)

func TestAppFlag(t *testing.T) {
	opts, err := New([]string{})
	require.NoError(t, err)
	assert.Equal(t, "dapr-placement-0", opts.RaftID)
	assert.Equal(t, []peers.PeerInfo{{ID: "dapr-placement-0", Address: "127.0.0.1:8201"}}, opts.RaftPeers)
	assert.True(t, opts.RaftInMemEnabled)
	assert.Empty(t, opts.RaftLogStorePath)
	assert.Equal(t, 50005, opts.PlacementPort)
	assert.Equal(t, 8080, opts.HealthzPort)
	assert.False(t, opts.TLSEnabled)
	assert.False(t, opts.MetadataEnabled)
	assert.Equal(t, 100, opts.ReplicationFactor)
	assert.Equal(t, "localhost", opts.TrustDomain)
	assert.Equal(t, "/var/run/secrets/dapr.io/tls/ca.crt", opts.TrustAnchorsFile)
	assert.Equal(t, "dapr-sentry.default.svc:443", opts.SentryAddress)
	assert.Equal(t, "info", opts.Logger.OutputLevel)
	assert.False(t, opts.Logger.JSONFormatEnabled)
	assert.True(t, opts.Metrics.Enabled())
	assert.Equal(t, "9090", opts.Metrics.Port())
	assert.Equal(t, 2*time.Second, opts.KeepAliveTime)
	assert.Equal(t, 3*time.Second, opts.KeepAliveTimeout)
	assert.Equal(t, 8*time.Second, opts.DisseminateTimeout)
}

func TestInitialCluster(t *testing.T) {
	peerAddressTests := []struct {
		name string
		in   []string
		out  []peers.PeerInfo
	}{
		{
			"one address",
			[]string{
				"--initial-cluster", "node0=127.0.0.1:3030",
			},
			[]peers.PeerInfo{
				{ID: "node0", Address: "127.0.0.1:3030"},
			},
		}, {
			"three addresses in two flags",
			[]string{
				"--initial-cluster", "node0=127.0.0.1:3030",
				"--initial-cluster", "node1=127.0.0.1:3031,node2=127.0.0.1:3032",
			},
			[]peers.PeerInfo{
				{ID: "node0", Address: "127.0.0.1:3030"},
				{ID: "node1", Address: "127.0.0.1:3031"},
				{ID: "node2", Address: "127.0.0.1:3032"},
			},
		}, {
			"one address is invalid",
			[]string{
				"--initial-cluster", "127.0.0.1:3030,node1=127.0.0.1:3031,node2=127.0.0.1:3032",
			},
			[]peers.PeerInfo{
				{ID: "node1", Address: "127.0.0.1:3031"},
				{ID: "node2", Address: "127.0.0.1:3032"},
			},
		},
	}

	for _, tt := range peerAddressTests {
		t.Run(tt.name, func(t *testing.T) {
			opts, err := New(tt.in)
			require.NoError(t, err)
			assert.Equal(t, tt.out, opts.RaftPeers)
		})
	}
}

func TestOptsFromEnvVariables(t *testing.T) {
	t.Run("metadata enabled", func(t *testing.T) {
		t.Setenv("DAPR_PLACEMENT_METADATA_ENABLED", "true")

		opts, err := New([]string{})
		require.NoError(t, err)
		assert.True(t, opts.MetadataEnabled)
	})
}

func TestValidateFlags(t *testing.T) {
	testCases := []struct {
		name  string
		arg   string
		value string
	}{
		{
			"keepalive-time too low",
			"keepalive-time",
			"0.5s",
		},
		{
			"keepalive-time too high",
			"keepalive-time",
			"11s",
		},
		{
			"keepalive-timeout too low",
			"keepalive-timeout",
			"0.5s",
		},
		{
			"keepalive-timeout too high",
			"keepalive-timeout",
			"11s",
		},
	}
	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New([]string{"--" + tt.arg, tt.value})
			require.Error(t, err)
			require.Contains(t, err.Error(), "invalid value for "+tt.arg)
		})
	}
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
			assert.Equal(t, tc.expected, opts.PlacementListenAddress)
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
	assert.Equal(t, "127.0.0.1", opts.PlacementListenAddress)
	assert.Equal(t, "0.0.0.0", opts.Metrics.ListenAddress())
}
