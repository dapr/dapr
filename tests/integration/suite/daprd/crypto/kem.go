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
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/suite"
	kitcrypto "github.com/dapr/kit/crypto"
)

func init() {
	suite.Register(new(kem))
}

// kem tests the post-quantum hybrid KEM key-wrap algorithms of the high-level crypto API.
type kem struct {
	daprd *daprd.Daprd
}

func (k *kem) Setup(t *testing.T) []framework.Option {
	dir := t.TempDir()
	for _, alg := range kitcrypto.SupportedKEMAlgorithms() {
		priv, pub, err := kitcrypto.GenerateKEMKey(alg)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, alg+".pem"), priv, 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, alg+".pub.pem"), pub, 0o600))

		other, _, err := kitcrypto.GenerateKEMKey(alg)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, alg+".other.pem"), other, 0o600))
	}

	k.daprd = daprd.New(t, daprd.WithResourceFiles(fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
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
		framework.WithProcesses(k.daprd),
	}
}

func (k *kem) Run(t *testing.T, ctx context.Context) {
	k.daprd.WaitUntilRunning(t, ctx)
	httpClient := client.HTTP(t)

	// More than one segment
	message := bytes.Repeat([]byte("hello world "), 10_000)

	httpDo := func(t *testing.T, op, key, alg string, body []byte) (int, []byte) {
		t.Helper()
		url := fmt.Sprintf("http://%s/v1.0-alpha1/crypto/mycrypto/%s", k.daprd.HTTPAddress(), op)
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("dapr-key-name", key)
		if alg != "" {
			req.Header.Set("dapr-key-wrap-algorithm", alg)
		}
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		respBody, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, respBody
	}

	for _, alg := range kitcrypto.SupportedKEMAlgorithms() {
		private, public, other := alg+".pem", alg+".pub.pem", alg+".other.pem"

		t.Run(alg+" grpc", func(t *testing.T) {
			for _, encKey := range []string{public, private} {
				enc, err := k.daprd.Encrypt(t, ctx, "mycrypto", encKey, alg, message)
				require.NoError(t, err)
				assert.Contains(t, string(enc[:64]), fmt.Sprintf(`"kw":%d`, map[string]int{"MLKEM768-X25519": 6, "MLKEM1024-P384": 7}[alg]))

				dec, err := k.daprd.Decrypt(t, ctx, "mycrypto", private, enc)
				require.NoError(t, err)
				assert.Equal(t, message, dec)

				_, err = k.daprd.Decrypt(t, ctx, "mycrypto", other, enc)
				require.Error(t, err)
				_, err = k.daprd.Decrypt(t, ctx, "mycrypto", public, enc)
				require.Error(t, err)
			}
		})

		t.Run(alg+" http", func(t *testing.T) {
			status, enc := httpDo(t, "encrypt", public, alg, message)
			require.Equal(t, http.StatusOK, status, string(enc))

			status, dec := httpDo(t, "decrypt", private, "", enc)
			require.Equal(t, http.StatusOK, status, string(dec))
			assert.Equal(t, message, dec)

			status, _ = httpDo(t, "decrypt", other, "", enc)
			assert.NotEqual(t, http.StatusOK, status)
			status, _ = httpDo(t, "decrypt", public, "", enc)
			assert.NotEqual(t, http.StatusOK, status)

			// Documents are interchangeable between the two APIs
			dec, err := k.daprd.Decrypt(t, ctx, "mycrypto", private, enc)
			require.NoError(t, err)
			assert.Equal(t, message, dec)
		})

		t.Run(alg+" key cannot be used with other algorithms", func(t *testing.T) {
			for _, otherAlg := range []string{"AES", "A256CBC", "RSA"} {
				_, err := k.daprd.Encrypt(t, ctx, "mycrypto", private, otherAlg, message)
				require.Error(t, err)
			}
		})
	}
}
