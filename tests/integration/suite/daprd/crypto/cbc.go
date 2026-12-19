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

package crypto

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(cbc))
}

// cbc tests the AES-CBC key-wrap algorithms of the high-level crypto API.
type cbc struct {
	daprd *daprd.Daprd
}

func (c *cbc) Setup(t *testing.T) []framework.Option {
	dir := t.TempDir()
	for name, size := range map[string]int{"aes128": 16, "aes192": 24, "aes256": 32} {
		key := make([]byte, size)
		for i := range key {
			key[i] = byte(i)
		}
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), key, 0o600))
	}

	c.daprd = daprd.New(t, daprd.WithResourceFiles(fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mycrypto
spec:
  type: crypto.dapr.localstorage
  version: v1
  metadata:
    - name: path
      value: '%s'
`, dir)))

	return []framework.Option{
		framework.WithProcesses(c.daprd),
	}
}

func (c *cbc) Run(t *testing.T, ctx context.Context) {
	c.daprd.WaitUntilRunning(t, ctx)

	for alg, key := range map[string]string{
		"A128CBC":       "aes128",
		"A192CBC":       "aes192",
		"A256CBC":       "aes256",
		"A256CBC-NOPAD": "aes256",
	} {
		t.Run(alg, func(t *testing.T) {
			enc, err := c.daprd.Encrypt(t, ctx, "mycrypto", key, alg, []byte("hello"))
			require.NoError(t, err)
			dec, err := c.daprd.Decrypt(t, ctx, "mycrypto", key, enc)
			require.NoError(t, err)
			assert.Equal(t, "hello", string(dec))
		})
	}

	// A failed call must also not block daprd from shutting down
	t.Run("wrong key", func(t *testing.T) {
		enc, err := c.daprd.Encrypt(t, ctx, "mycrypto", "aes256", "A256CBC", []byte("hello"))
		require.NoError(t, err)
		_, err = c.daprd.Decrypt(t, ctx, "mycrypto", "aes128", enc)
		require.ErrorContains(t, err, "failed to validate the document's signature")
		_, err = c.daprd.Encrypt(t, ctx, "mycrypto", "aes128", "A256CBC", []byte("hello"))
		require.Error(t, err)
	})
}
