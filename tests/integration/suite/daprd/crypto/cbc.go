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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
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

	c.daprd = daprd.New(t, daprd.WithResourceFiles(localStorageComponent(dir)))

	return []framework.Option{
		framework.WithProcesses(c.daprd),
	}
}

func (c *cbc) Run(t *testing.T, ctx context.Context) {
	c.daprd.WaitUntilRunning(t, ctx)
	client := c.daprd.GRPCClient(t, ctx)

	for alg, key := range map[string]string{
		"A128CBC":       "aes128",
		"A192CBC":       "aes192",
		"A256CBC":       "aes256",
		"A256CBC-NOPAD": "aes256",
	} {
		t.Run(alg, func(t *testing.T) {
			enc, err := encrypt(ctx, client, key, alg, []byte("hello"))
			require.NoError(t, err)
			dec, err := decrypt(ctx, client, key, enc)
			require.NoError(t, err)
			assert.Equal(t, "hello", string(dec))
		})
	}

	// A failed call must also not block daprd from shutting down
	t.Run("wrong key", func(t *testing.T) {
		enc, err := encrypt(ctx, client, "aes256", "A256CBC", []byte("hello"))
		require.NoError(t, err)
		_, err = decrypt(ctx, client, "aes128", enc)
		require.ErrorContains(t, err, "failed to validate the document's signature")
		_, err = encrypt(ctx, client, "aes128", "A256CBC", []byte("hello"))
		require.Error(t, err)
	})
}

func localStorageComponent(dir string) string {
	return fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: mycrypto
spec:
  type: crypto.dapr.localstorage
  version: v1
  metadata:
    - name: path
      value: '%s'
`, dir)
}

func encrypt(ctx context.Context, client rtv1.DaprClient, key, alg string, data []byte) ([]byte, error) {
	// Cancelling closes the stream when returning early on an error, so daprd can shut down
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := client.EncryptAlpha1(ctx)
	if err != nil {
		return nil, err
	}
	err = stream.Send(&rtv1.EncryptRequest{
		Options: &rtv1.EncryptRequestOptions{
			ComponentName:    "mycrypto",
			KeyName:          key,
			KeyWrapAlgorithm: alg,
		},
		Payload: &commonv1.StreamPayload{Data: data},
	})
	if err != nil {
		return nil, err
	}
	if err = stream.CloseSend(); err != nil {
		return nil, err
	}
	var out []byte
	for {
		resp, err := stream.Recv()
		out = append(out, resp.GetPayload().GetData()...)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

func decrypt(ctx context.Context, client rtv1.DaprClient, key string, data []byte) ([]byte, error) {
	// Cancelling closes the stream when returning early on an error, so daprd can shut down
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := client.DecryptAlpha1(ctx)
	if err != nil {
		return nil, err
	}
	err = stream.Send(&rtv1.DecryptRequest{
		Options: &rtv1.DecryptRequestOptions{
			ComponentName: "mycrypto",
			KeyName:       key,
		},
		Payload: &commonv1.StreamPayload{Data: data},
	})
	if err != nil {
		return nil, err
	}
	if err = stream.CloseSend(); err != nil {
		return nil, err
	}
	var out []byte
	for {
		resp, err := stream.Recv()
		out = append(out, resp.GetPayload().GetData()...)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}
