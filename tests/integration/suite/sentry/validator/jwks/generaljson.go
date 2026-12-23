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

package jwks

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sentrypbv1 "github.com/dapr/dapr/pkg/proto/sentry/v1"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(generalJSON))
}

// generalJSON tests that Sentry refuses a token in the general JSON
// serialization, even when its signature is valid. Each entry in
// "signatures" would otherwise be verified over the whole payload.
type generalJSON struct {
	jwks
}

func (g *generalJSON) Run(t *testing.T, ctx context.Context) {
	g.proc.WaitUntilRunning(t, ctx)

	_, privKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	csr, err := generateCSR("myapp", privKey)
	require.NoError(t, err)

	signed, err := signJWT(generateJWT("spiffe://public/ns/default/myapp"))
	require.NoError(t, err)
	parts := strings.Split(string(signed), ".")
	require.Len(t, parts, 3)

	token, err := json.Marshal(map[string]any{
		"payload": parts[1],
		"signatures": []map[string]string{
			{"protected": parts[0], "signature": parts[2]},
		},
	})
	require.NoError(t, err)

	conn := g.proc.DialGRPC(t, ctx, "spiffe://localhost/ns/default/dapr-sentry")
	client := sentrypbv1.NewCAClient(conn)

	_, err = client.SignCertificate(ctx, &sentrypbv1.SignCertificateRequest{
		Id:                        "myapp",
		Namespace:                 "default",
		CertificateSigningRequest: csr,
		TokenValidator:            sentrypbv1.SignCertificateRequest_JWKS,
		Token:                     string(token),
	})
	require.Error(t, err)
	s, ok := status.FromError(err)
	require.True(t, ok)
	require.Equal(t, codes.PermissionDenied, s.Code())
	require.Contains(t, s.Message(), "token validation failed")
}
