/*
Copyright 2025 The Dapr Authors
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

package bundle

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/stretchr/testify/require"

	"github.com/dapr/kit/crypto/spiffe"
)

func TestGenerateX509Bundle(t *testing.T) {
	// Create a root key for testing
	_, x509RootKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	trustDomain := "test.example.com"
	allowedClockSkew := 5 * time.Minute
	overrideTTL := 24 * time.Hour

	t.Run("with x509", func(t *testing.T) {
		bundle, err := GenerateX509(OptionsX509{
			X509RootKey:      x509RootKey,
			TrustDomain:      trustDomain,
			AllowedClockSkew: allowedClockSkew,
			OverrideCATTL:    &overrideTTL,
		})
		require.NoError(t, err)

		// Verify X.509 components are present
		require.NotEmpty(t, bundle.TrustAnchors)
		require.NotEmpty(t, bundle.IssChainPEM)
		require.NotEmpty(t, bundle.IssKeyPEM)
		require.NotNil(t, bundle.IssChain)
		require.NotNil(t, bundle.IssKey)

		// Parse the generated certificates to verify them
		rootCert, _ := decodePEM(t, bundle.TrustAnchors)
		require.NotNil(t, rootCert)

		// Verify TTL override was applied
		require.WithinDuration(t, time.Now().Add(overrideTTL), rootCert.NotAfter, time.Minute)
	})

	t.Run("with nil TTL override", func(t *testing.T) {
		bundle, err := GenerateX509(OptionsX509{
			X509RootKey:      x509RootKey,
			TrustDomain:      trustDomain,
			AllowedClockSkew: allowedClockSkew,
			OverrideCATTL:    nil,
		})
		require.NoError(t, err)

		// Verify X.509 components are present with default TTL
		block, _ := decodePEM(t, bundle.TrustAnchors)
		rootCert, err := x509.ParseCertificate(block.Raw)
		require.NoError(t, err)

		// Default TTL is typically 1 year
		expectedDefaultTTL := time.Hour * 24 * 365
		require.WithinDuration(t, time.Now().Add(expectedDefaultTTL), rootCert.NotAfter, time.Hour*24)
	})
}

func TestGenerateX509BundleKeyAlgorithm(t *testing.T) {
	ec := func(curve elliptic.Curve) func(any) bool {
		return func(pub any) bool {
			key, ok := pub.(*ecdsa.PublicKey)
			return ok && key.Curve == curve
		}
	}
	rsaBits := func(bits int) func(any) bool {
		return func(pub any) bool {
			key, ok := pub.(*rsa.PublicKey)
			return ok && key.N.BitLen() == bits
		}
	}
	isMLDSA := func(params mldsa.Parameters) func(any) bool {
		return func(pub any) bool {
			key, ok := pub.(*mldsa.PublicKey)
			return ok && key.Parameters() == params
		}
	}
	isEd25519 := func(pub any) bool {
		_, ok := pub.(ed25519.PublicKey)
		return ok
	}

	tests := map[spiffe.KeyAlgorithm]func(any) bool{
		spiffe.KeyAlgorithmEd25519:   isEd25519,
		spiffe.KeyAlgorithmECDSA:     ec(elliptic.P256()),
		spiffe.KeyAlgorithmECDSAP384: ec(elliptic.P384()),
		spiffe.KeyAlgorithmRSA:       rsaBits(2048),
		spiffe.KeyAlgorithmRSA3072:   rsaBits(3072),
		spiffe.KeyAlgorithmRSA4096:   rsaBits(4096),
		spiffe.KeyAlgorithmMLDSA65:   isMLDSA(mldsa.MLDSA65()),
		spiffe.KeyAlgorithmMLDSA87:   isMLDSA(mldsa.MLDSA87()),
	}
	sigAlgs := map[spiffe.KeyAlgorithm]x509.SignatureAlgorithm{
		spiffe.KeyAlgorithmMLDSA65: x509.MLDSA65,
		spiffe.KeyAlgorithmMLDSA87: x509.MLDSA87,
	}

	for alg, isAlg := range tests {
		t.Run(alg.String(), func(t *testing.T) {
			t.Parallel()

			bundle, err := GenerateX509(OptionsX509{
				KeyAlgorithm:     alg,
				TrustDomain:      "test.example.com",
				AllowedClockSkew: time.Minute,
			})
			require.NoError(t, err)

			rootCert, _ := decodePEM(t, bundle.TrustAnchors)
			require.True(t, isAlg(rootCert.PublicKey), "root key is %T", rootCert.PublicKey)

			require.Len(t, bundle.IssChain, 1)
			issCert := bundle.IssChain[0]
			require.True(t, isAlg(issCert.PublicKey), "issuer key is %T", issCert.PublicKey)
			require.True(t, isAlg(bundle.IssKey.(crypto.Signer).Public()), "issuer private key is %T", bundle.IssKey)

			roots := x509.NewCertPool()
			roots.AddCert(rootCert)
			_, err = issCert.Verify(x509.VerifyOptions{Roots: roots})
			require.NoError(t, err)

			if sigAlg, ok := sigAlgs[alg]; ok {
				require.Equal(t, sigAlg, rootCert.SignatureAlgorithm)
				require.Equal(t, sigAlg, issCert.SignatureAlgorithm)
			}

			issKey, err := x509.ParsePKCS8PrivateKey(pemBlock(t, bundle.IssKeyPEM))
			require.NoError(t, err)
			require.True(t, isAlg(issKey.(crypto.Signer).Public()))
		})
	}

	t.Run("a given root key is used with the issuer key algorithm", func(t *testing.T) {
		_, rootKey, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)

		bundle, err := GenerateX509(OptionsX509{
			X509RootKey:      rootKey,
			KeyAlgorithm:     spiffe.KeyAlgorithmECDSAP384,
			TrustDomain:      "test.example.com",
			AllowedClockSkew: time.Minute,
		})
		require.NoError(t, err)

		rootCert, _ := decodePEM(t, bundle.TrustAnchors)
		require.True(t, rootKey.Public().(ed25519.PublicKey).Equal(rootCert.PublicKey))
		require.True(t, ec(elliptic.P384())(bundle.IssChain[0].PublicKey))
		require.NoError(t, bundle.IssChain[0].CheckSignatureFrom(rootCert))
	})
}

func pemBlock(t *testing.T, data []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(data)
	require.NotNil(t, block)
	return block.Bytes
}

func TestGenerateJWTBundle(t *testing.T) {
	// Create a separate JWT key for testing
	jwtRootKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	trustDomain := "test.example.com"

	t.Run("with jwt", func(t *testing.T) {
		bundle, err := GenerateJWT(OptionsJWT{
			JWTRootKey:  jwtRootKey,
			TrustDomain: trustDomain,
		})
		require.NoError(t, err)

		// Verify JWT components are present
		require.NotNil(t, bundle.SigningKey)
		require.NotEmpty(t, bundle.SigningKeyPEM)
		require.NotNil(t, bundle.JWKS)
		require.NotEmpty(t, bundle.JWKSJson)

		// Parse JWKS to verify it
		var jwksSet map[string]any
		err = json.Unmarshal(bundle.JWKSJson, &jwksSet)
		require.NoError(t, err)

		// Verify key has expected attributes
		keys, ok := jwksSet["keys"].([]any)
		require.True(t, ok)
		require.Len(t, keys, 1)

		k, err := jwk.Import(bundle.SigningKey)
		require.NoError(t, err)
		tp, err := k.Thumbprint(DefaultKeyThumbprintAlgorithm)
		require.NoError(t, err)
		key := keys[0].(map[string]any)
		require.Equal(t, base64.StdEncoding.EncodeToString(tp), key["kid"])
		require.Equal(t, DefaultJWTSignatureAlgorithm.String(), key["alg"])
	})
}

// Helper to decode PEM
func decodePEM(t *testing.T, pemData []byte) (*x509.Certificate, *x509.Certificate) {
	block, rest := pem.Decode(pemData)
	require.NotNil(t, block)

	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)

	var issuer *x509.Certificate
	if len(rest) > 0 {
		block, _ = pem.Decode(rest)
		if block != nil {
			issuer, err = x509.ParseCertificate(block.Bytes)
			require.NoError(t, err)
		}
	}

	return cert, issuer
}
