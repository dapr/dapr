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
	suite.Register(new(flattenedJSON))
}

// flattenedJSON tests that Sentry refuses a flattened JSON JWS whose signed
// payload is another app's token and whose unsigned outer object carries the
// claims of the requested app.
type flattenedJSON struct {
	jwks
}

func (f *flattenedJSON) Run(t *testing.T, ctx context.Context) {
	f.proc.WaitUntilRunning(t, ctx)

	_, privKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	csr, err := generateCSR("myapp", privKey)
	require.NoError(t, err)

	signed, err := signJWT(generateJWT("spiffe://public/ns/default/otherapp"))
	require.NoError(t, err)
	parts := strings.Split(string(signed), ".")
	require.Len(t, parts, 3)

	claims, err := generateJWT("spiffe://public/ns/default/myapp").Build()
	require.NoError(t, err)
	claimsJSON, err := json.Marshal(claims)
	require.NoError(t, err)
	forged := map[string]any{}
	require.NoError(t, json.Unmarshal(claimsJSON, &forged))
	forged["protected"] = parts[0]
	forged["payload"] = parts[1]
	forged["signature"] = parts[2]
	token, err := json.Marshal(forged)
	require.NoError(t, err)

	conn := f.proc.DialGRPC(t, ctx, "spiffe://localhost/ns/default/dapr-sentry")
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
