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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/utils"
	"github.com/dapr/kit/crypto/spiffe"
)

func TestCAKeyAlgorithm(t *testing.T) {
	t.Run("nil when the flag is not set", func(t *testing.T) {
		opts := New([]string{})
		require.NoError(t, opts.Validate())
		assert.Nil(t, opts.CAKeyAlgorithm)
	})

	for name, exp := range map[string]spiffe.KeyAlgorithm{
		"ed25519":    spiffe.KeyAlgorithmEd25519,
		"ecdsa":      spiffe.KeyAlgorithmECDSA,
		"ecdsa-p256": spiffe.KeyAlgorithmECDSA,
		"ECDSA-P384": spiffe.KeyAlgorithmECDSAP384,
		"rsa":        spiffe.KeyAlgorithmRSA,
		"rsa-2048":   spiffe.KeyAlgorithmRSA,
		"rsa-3072":   spiffe.KeyAlgorithmRSA3072,
		"rsa-4096":   spiffe.KeyAlgorithmRSA4096,
		"mldsa65":    spiffe.KeyAlgorithmMLDSA65,
		"ml-dsa-65":  spiffe.KeyAlgorithmMLDSA65,
		"mldsa87":    spiffe.KeyAlgorithmMLDSA87,
		"ML-DSA-87":  spiffe.KeyAlgorithmMLDSA87,
	} {
		t.Run(name, func(t *testing.T) {
			opts := New([]string{"--ca-key-algorithm", name})
			require.NoError(t, opts.Validate())
			require.NotNil(t, opts.CAKeyAlgorithm)
			assert.Equal(t, exp, *opts.CAKeyAlgorithm)
		})
	}

	for _, name := range []string{"", "rsa-1024", "ecdsa-p521"} {
		t.Run("invalid "+name, func(t *testing.T) {
			opts := New([]string{"--ca-key-algorithm", name})
			require.ErrorContains(t, opts.Validate(), "ca-key-algorithm")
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

			opts := New(tc.args)
			assert.Equal(t, tc.expected, opts.ListenAddress)
			assert.Equal(t, tc.expected, opts.HealthzListenAddress)
			assert.Equal(t, tc.expected, opts.Metrics.ListenAddress())
		})
	}
}
