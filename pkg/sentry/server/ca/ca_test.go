/*
Copyright 2023 The Dapr Authors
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

package ca

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	jwx_jwt "github.com/lestrrat-go/jwx/v3/jwt"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/modes"
	"github.com/dapr/dapr/pkg/sentry/config"
	ca_bundle "github.com/dapr/dapr/pkg/sentry/server/ca/bundle"
	"github.com/dapr/dapr/pkg/sentry/server/ca/jwt"
	"github.com/dapr/dapr/pkg/sentry/server/images"
	"github.com/dapr/kit/crypto/pem"
	"github.com/dapr/kit/crypto/spiffe"
	"github.com/dapr/kit/ptr"
)

func TestNew(t *testing.T) {
	t.Run("if no existing bundle exist, new should generate a new bundle",
		func(t *testing.T) {
			t.Setenv("NAMESPACE", "dapr-test")
			t.Cleanup(func() {
				os.Unsetenv("NAMESPACE")
			})

			dir := t.TempDir()
			rootCertPath := filepath.Join(dir, "root.cert")
			issuerCertPath := filepath.Join(dir, "issuer.cert")
			issuerKeyPath := filepath.Join(dir, "issuer.key")
			config := config.Config{
				RootCertPath:   rootCertPath,
				IssuerCertPath: issuerCertPath,
				IssuerKeyPath:  issuerKeyPath,
				JWT: config.ConfigJWT{
					Enabled: true,
					TTL:     config.DefaultJWTTTL,
				},
				TrustDomain: "test.example.com",
				Mode:        modes.StandaloneMode,
			}

			_, err := New(t.Context(), config)
			require.NoError(t, err)

			// Check that all certificate and key files were generated
			require.FileExists(t, rootCertPath)
			require.FileExists(t, issuerCertPath)
			require.FileExists(t, issuerKeyPath)

			rootCert, err := os.ReadFile(rootCertPath)
			require.NoError(t, err)
			issuerCert, err := os.ReadFile(issuerCertPath)
			require.NoError(t, err)
			issuerKey, err := os.ReadFile(issuerKeyPath)
			require.NoError(t, err)

			// Verify certificate content
			rootCertX509, err := pem.DecodePEMCertificates(rootCert)
			require.NoError(t, err)
			require.Len(t, rootCertX509, 1)
			assert.Equal(t, []string{"test.example.com"}, rootCertX509[0].Subject.Organization)

			issuerCertX509, err := pem.DecodePEMCertificates(issuerCert)
			require.NoError(t, err)
			require.Len(t, issuerCertX509, 1)
			assert.Equal(t, []string{"spiffe://test.example.com/ns/dapr-test/dapr-sentry"}, issuerCertX509[0].Subject.Organization)

			issuerKeyPK, err := pem.DecodePEMPrivateKey(issuerKey)
			require.NoError(t, err)

			require.NoError(t, issuerCertX509[0].CheckSignatureFrom(rootCertX509[0]))
			ok, err := pem.PublicKeysEqual(issuerCertX509[0].PublicKey, issuerKeyPK.Public())
			require.NoError(t, err)
			assert.True(t, ok)
		})

	t.Run("if no existing bundle exist, new should generate a new bundle with jwt",
		func(t *testing.T) {
			t.Setenv("NAMESPACE", "dapr-test")
			t.Cleanup(func() {
				os.Unsetenv("NAMESPACE")
			})

			dir := t.TempDir()
			rootCertPath := filepath.Join(dir, "root.cert")
			issuerCertPath := filepath.Join(dir, "issuer.cert")
			issuerKeyPath := filepath.Join(dir, "issuer.key")
			jwksPath := filepath.Join(dir, "jwks.json")
			jwtKeyPath := filepath.Join(dir, "jwt.key")
			config := config.Config{
				RootCertPath:   rootCertPath,
				IssuerCertPath: issuerCertPath,
				IssuerKeyPath:  issuerKeyPath,
				JWT: config.ConfigJWT{
					Enabled:          true,
					JWKSPath:         jwksPath,
					SigningKeyPath:   jwtKeyPath,
					SigningAlgorithm: ca_bundle.DefaultJWTSignatureAlgorithm.String(),
					TTL:              config.DefaultJWTTTL,
				},
				TrustDomain: "test.example.com",
				Mode:        modes.StandaloneMode,
			}

			caObj, err := New(t.Context(), config)
			require.NoError(t, err)

			// Check that all certificate and key files were generated
			require.FileExists(t, rootCertPath)
			require.FileExists(t, issuerCertPath)
			require.FileExists(t, issuerKeyPath)
			require.FileExists(t, jwksPath)
			require.FileExists(t, jwtKeyPath)

			rootCert, err := os.ReadFile(rootCertPath)
			require.NoError(t, err)
			issuerCert, err := os.ReadFile(issuerCertPath)
			require.NoError(t, err)
			require.NotEmpty(t, issuerCert)
			issuerKey, err := os.ReadFile(issuerKeyPath)
			require.NoError(t, err)
			jwksData, err := os.ReadFile(jwksPath)
			require.NoError(t, err)
			jwtKey, err := os.ReadFile(jwtKeyPath)
			require.NoError(t, err)

			// Verify certificate content
			rootCertX509, err := pem.DecodePEMCertificates(rootCert)
			require.NoError(t, err)
			require.Len(t, rootCertX509, 1)
			assert.Equal(t, []string{"test.example.com"}, rootCertX509[0].Subject.Organization)

			issuerCertX509, err := pem.DecodePEMCertificates(issuerCert)
			require.NoError(t, err)
			require.Len(t, issuerCertX509, 1)
			assert.Equal(t, []string{"spiffe://test.example.com/ns/dapr-test/dapr-sentry"}, issuerCertX509[0].Subject.Organization)

			issuerKeyPK, err := pem.DecodePEMPrivateKey(issuerKey)
			require.NoError(t, err)

			require.NoError(t, issuerCertX509[0].CheckSignatureFrom(rootCertX509[0]))
			ok, err := pem.PublicKeysEqual(issuerCertX509[0].PublicKey, issuerKeyPK.Public())
			require.NoError(t, err)
			assert.True(t, ok)

			// Verify JWT content
			require.NotEmpty(t, jwksData)
			jwks, err := jwk.Parse(jwksData)
			require.NoError(t, err)
			require.NotNil(t, jwks)

			// JWKS should have exactly one key
			require.Equal(t, 1, jwks.Len(), "JWKS should contain exactly one key")

			// Get the first key from the jwks
			key, ok := jwks.Key(0)
			require.True(t, ok, "JWKS should contain a key at index 0")
			require.NotNil(t, key)

			// Key should have the expected key ID and algorithm
			thumbprint, err := key.Thumbprint(ca_bundle.DefaultKeyThumbprintAlgorithm)
			require.NoError(t, err)
			var kid any
			ok = key.Get(jwk.KeyIDKey, &kid) == nil
			require.True(t, ok, "Key should have a key ID")
			require.Equal(t, base64.StdEncoding.EncodeToString(thumbprint), kid)

			var alg any
			ok = key.Get(jwk.AlgorithmKey, &alg) == nil
			require.True(t, ok, "Key should have an algorithm")
			algStr := alg.(jwa.SignatureAlgorithm).String()
			require.Equal(t, ca_bundle.DefaultJWTSignatureAlgorithm.String(), algStr)

			// JWT key should be valid
			jwtKeyPK, err := pem.DecodePEMPrivateKey(jwtKey)
			require.NoError(t, err)
			require.IsType(t, &rsa.PrivateKey{}, jwtKeyPK)
			assert.Equal(t, 3072, jwtKeyPK.(*rsa.PrivateKey).N.BitLen())

			// Verify JWT functionality by generating a token
			caInstance := caObj.(*ca)
			require.NotNil(t, caInstance.Issuer)

			// Generate a JWT
			jwtToken, err := caInstance.Generate(t.Context(), &jwt.Request{
				TrustDomain: spiffeid.RequireTrustDomainFromString("test.example.com"),
				Audiences:   []string{"test.example.com"},
				Namespace:   "test-namespace",
				AppID:       "test-app",
				TTL:         time.Hour,
			})
			require.NoError(t, err)
			require.NotEmpty(t, jwtToken)

			// Parse and verify the token using the JWKS
			parsedToken, err := jwx_jwt.Parse([]byte(jwtToken),
				jwx_jwt.WithKeySet(jwks),
				jwx_jwt.WithValidate(true))
			require.NoError(t, err)

			// Verify token claims
			var sub any
			ok = parsedToken.Get("sub", &sub) == nil
			require.True(t, ok, "subject claim should exist")
			require.Equal(t, "spiffe://test.example.com/ns/test-namespace/test-app", sub)
		})

	t.Run("if existing pool, new should load from it",
		func(t *testing.T) {
			dir := t.TempDir()
			rootCertPath := filepath.Join(dir, "root.cert")
			issuerCertPath := filepath.Join(dir, "issuer.cert")
			issuerKeyPath := filepath.Join(dir, "issuer.key")
			config := config.Config{
				RootCertPath:   rootCertPath,
				IssuerCertPath: issuerCertPath,
				IssuerKeyPath:  issuerKeyPath,
				Mode:           modes.StandaloneMode,
			}

			rootPEM, rootCrt, _, rootPK := genCrt(t, "root", nil, nil)
			rootPEM2, _, _, _ := genCrt(t, "root2", nil, nil)
			int1PEM, int1Crt, _, int1PK := genCrt(t, "int1", rootCrt, rootPK)
			int2PEM, int2Crt, int2PKPEM, int2PK := genCrt(t, "int2", int1Crt, int1PK)

			//nolint:gocritic
			rootFileContents := append(rootPEM, rootPEM2...)
			//nolint:gocritic
			issuerFileContents := append(int2PEM, int1PEM...)
			issuerKeyFileContents := int2PKPEM

			require.NoError(t, os.WriteFile(rootCertPath, rootFileContents, 0o600))
			require.NoError(t, os.WriteFile(issuerCertPath, issuerFileContents, 0o600))
			require.NoError(t, os.WriteFile(issuerKeyPath, issuerKeyFileContents, 0o600))

			caImp, err := New(t.Context(), config)
			require.NoError(t, err)

			rootCert, err := os.ReadFile(rootCertPath)
			require.NoError(t, err)
			issuerCert, err := os.ReadFile(issuerCertPath)
			require.NoError(t, err)
			issuerKey, err := os.ReadFile(issuerKeyPath)
			require.NoError(t, err)

			assert.Equal(t, rootFileContents, rootCert)
			assert.Equal(t, issuerFileContents, issuerCert)
			assert.Equal(t, issuerKeyFileContents, issuerKey)

			// Only compare the X.509 certificate fields, not the JWT fields
			bundle := caImp.(*ca).bundle
			assert.Equal(t, rootFileContents, bundle.X509.TrustAnchors)
			assert.Equal(t, issuerFileContents, bundle.X509.IssChainPEM)
			assert.Equal(t, issuerKeyFileContents, bundle.X509.IssKeyPEM)
			assert.Equal(t, []*x509.Certificate{int2Crt, int1Crt}, bundle.X509.IssChain)
			assert.Equal(t, int2PK, bundle.X509.IssKey)
		})

	t.Run("if existing pool exists but root and intermediate are the same, new should fail when asked to generate JWT keys",
		func(t *testing.T) {
			dir := t.TempDir()
			rootCertPath := filepath.Join(dir, "root.cert")
			issuerCertPath := filepath.Join(dir, "issuer.cert")
			issuerKeyPath := filepath.Join(dir, "issuer.key")
			jwksPath := filepath.Join(dir, "jwks.json")
			jwtKeyPath := filepath.Join(dir, "jwt.key")
			config := config.Config{
				RootCertPath:   rootCertPath,
				IssuerCertPath: issuerCertPath,
				IssuerKeyPath:  issuerKeyPath,
				JWT: config.ConfigJWT{
					Enabled:          true,
					JWKSPath:         jwksPath,
					SigningKeyPath:   jwtKeyPath,
					SigningAlgorithm: ca_bundle.DefaultJWTSignatureAlgorithm.String(),
					TTL:              config.DefaultJWTTTL,
				},
				TrustDomain: "test.example.com",
				Mode:        modes.StandaloneMode,
			}

			rootPEM, _, rootPEMKey, _ := genCrt(t, "root", nil, nil)

			// both root and intermediate are the same document
			rootFileContents := rootPEM
			issuerFileContents := rootPEM
			issuerKeyFileContents := rootPEMKey

			require.NoError(t, os.WriteFile(rootCertPath, rootFileContents, 0o600))
			require.NoError(t, os.WriteFile(issuerCertPath, issuerFileContents, 0o600))
			require.NoError(t, os.WriteFile(issuerKeyPath, issuerKeyFileContents, 0o600))

			_, err := New(t.Context(), config)
			require.Error(t, err)
		})
}

func TestNewCAKeyAlgorithm(t *testing.T) {
	dir := t.TempDir()
	conf := config.Config{
		RootCertPath:   filepath.Join(dir, "root.cert"),
		IssuerCertPath: filepath.Join(dir, "issuer.cert"),
		IssuerKeyPath:  filepath.Join(dir, "issuer.key"),
		TrustDomain:    "test.example.com",
		Mode:           modes.StandaloneMode,
		CAKeyAlgorithm: ptr.Of(spiffe.KeyAlgorithmECDSAP384),
	}

	readAll := func() [3][]byte {
		var files [3][]byte
		for i, path := range []string{conf.RootCertPath, conf.IssuerCertPath, conf.IssuerKeyPath} {
			var err error
			files[i], err = os.ReadFile(path)
			require.NoError(t, err)
		}
		return files
	}

	assertP384 := func(t *testing.T, pub any) {
		t.Helper()
		key, ok := pub.(*ecdsa.PublicKey)
		require.True(t, ok, "expected *ecdsa.PublicKey, got %T", pub)
		assert.Equal(t, elliptic.P384(), key.Curve)
	}

	_, err := New(t.Context(), conf)
	require.NoError(t, err)
	generated := readAll()

	t.Run("a new CA uses the configured key algorithm", func(t *testing.T) {
		roots, err := pem.DecodePEMCertificates(generated[0])
		require.NoError(t, err)
		require.Len(t, roots, 1)
		assertP384(t, roots[0].PublicKey)

		issuers, err := pem.DecodePEMCertificates(generated[1])
		require.NoError(t, err)
		require.Len(t, issuers, 1)
		assertP384(t, issuers[0].PublicKey)
		require.NoError(t, issuers[0].CheckSignatureFrom(roots[0]))

		issKey, err := pem.DecodePEMPrivateKey(generated[2])
		require.NoError(t, err)
		assertP384(t, issKey.Public())
	})

	t.Run("a stored CA is kept when the configured key algorithm differs", func(t *testing.T) {
		conf.CAKeyAlgorithm = ptr.Of(spiffe.KeyAlgorithmRSA3072)
		caImp, err := New(t.Context(), conf)
		require.NoError(t, err)

		assert.Equal(t, generated, readAll())
		assertP384(t, caImp.(*ca).bundle.X509.IssChain[0].PublicKey)
	})
}

func TestNewCADefaultKeyAlgorithm(t *testing.T) {
	dir := t.TempDir()
	caImp, err := New(t.Context(), config.Config{
		RootCertPath:   filepath.Join(dir, "root.cert"),
		IssuerCertPath: filepath.Join(dir, "issuer.cert"),
		IssuerKeyPath:  filepath.Join(dir, "issuer.key"),
		TrustDomain:    "test.example.com",
		Mode:           modes.StandaloneMode,
	})
	require.NoError(t, err)

	rootPEM, err := os.ReadFile(filepath.Join(dir, "root.cert"))
	require.NoError(t, err)
	roots, err := pem.DecodePEMCertificates(rootPEM)
	require.NoError(t, err)

	for _, cert := range []*x509.Certificate{roots[0], caImp.(*ca).bundle.X509.IssChain[0]} {
		key, ok := cert.PublicKey.(*ecdsa.PublicKey)
		require.True(t, ok, "expected *ecdsa.PublicKey, got %T", cert.PublicKey)
		assert.Equal(t, elliptic.P384(), key.Curve)
	}
}

func TestStoredCAKeyAlgorithmDiffers(t *testing.T) {
	p384, err := spiffe.GenerateKey(spiffe.KeyAlgorithmECDSAP384)
	require.NoError(t, err)

	assert.False(t, storedCAKeyAlgorithmDiffers(nil, p384.Public()), "an unset algorithm never warns")
	assert.False(t, storedCAKeyAlgorithmDiffers(ptr.Of(spiffe.KeyAlgorithmECDSAP384), p384.Public()))
	assert.True(t, storedCAKeyAlgorithmDiffers(ptr.Of(spiffe.KeyAlgorithmEd25519), p384.Public()), "explicit Ed25519 differs from a stored P-384 key")
	assert.True(t, storedCAKeyAlgorithmDiffers(ptr.Of(spiffe.KeyAlgorithmRSA3072), p384.Public()))
}

func TestPublicKeyAlgorithm(t *testing.T) {
	for _, name := range []string{"ed25519", "ecdsa-p256", "ecdsa-p384", "rsa-2048", "rsa-3072", "mldsa65", "mldsa87"} {
		alg, err := spiffe.ParseKeyAlgorithm(name)
		require.NoError(t, err)
		key, err := spiffe.GenerateKey(alg)
		require.NoError(t, err)
		assert.Equal(t, alg.String(), publicKeyAlgorithm(key.Public()))
	}
}

func TestSignIdentityKeyAllowlist(t *testing.T) {
	dir := t.TempDir()
	ca, err := New(t.Context(), config.Config{
		RootCertPath:   filepath.Join(dir, "root.cert"),
		IssuerCertPath: filepath.Join(dir, "issuer.cert"),
		IssuerKeyPath:  filepath.Join(dir, "issuer.key"),
		TrustDomain:    "test.example.com",
		Mode:           modes.StandaloneMode,
	})
	require.NoError(t, err)

	rsa1024, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec
	require.NoError(t, err)
	p224, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	require.NoError(t, err)
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)

	sign := func(pub any) error {
		_, err := ca.SignIdentity(t.Context(), &SignRequest{
			PublicKey:   pub,
			TrustDomain: "test.example.com",
			Namespace:   "my-namespace",
			AppID:       "my-app-id",
		})
		return err
	}

	require.NoError(t, sign(p384.Public()))
	require.ErrorIs(t, sign(rsa1024.Public()), ErrPublicKeyNotAllowed)
	require.ErrorIs(t, sign(p224.Public()), ErrPublicKeyNotAllowed)
	require.ErrorIs(t, sign(nil), ErrPublicKeyNotAllowed)
}

func TestSignIdentityMLDSA(t *testing.T) {
	newCA := func(t *testing.T, alg spiffe.KeyAlgorithm, jwtEnabled bool) Signer {
		t.Helper()
		dir := t.TempDir()
		conf := config.Config{
			RootCertPath:    filepath.Join(dir, "root.cert"),
			IssuerCertPath:  filepath.Join(dir, "issuer.cert"),
			IssuerKeyPath:   filepath.Join(dir, "issuer.key"),
			TrustDomain:     "test.example.com",
			Mode:            modes.StandaloneMode,
			WorkloadCertTTL: time.Hour,
			CAKeyAlgorithm:  &alg,
		}
		if jwtEnabled {
			conf.JWT = config.ConfigJWT{
				Enabled:        true,
				SigningKeyPath: filepath.Join(dir, "jwt.key"),
				JWKSPath:       filepath.Join(dir, "jwks.json"),
				TTL:            time.Hour,
			}
		}
		signer, err := New(t.Context(), conf)
		require.NoError(t, err)
		return signer
	}

	leafAlgs := []spiffe.KeyAlgorithm{
		spiffe.KeyAlgorithmEd25519,
		spiffe.KeyAlgorithmECDSAP384,
		spiffe.KeyAlgorithmMLDSA65,
		spiffe.KeyAlgorithmMLDSA87,
	}

	for issAlg, expSigAlg := range map[spiffe.KeyAlgorithm]x509.SignatureAlgorithm{
		spiffe.KeyAlgorithmMLDSA65: x509.MLDSA65,
		spiffe.KeyAlgorithmMLDSA87: x509.MLDSA87,
		spiffe.KeyAlgorithmEd25519: x509.PureEd25519,
	} {
		for _, leafAlg := range leafAlgs {
			t.Run(issAlg.String()+" issuer signs "+leafAlg.String()+" leaf", func(t *testing.T) {
				t.Parallel()
				signer := newCA(t, issAlg, false)

				key, err := spiffe.GenerateKey(leafAlg)
				require.NoError(t, err)

				// Go through a CSR, as a workload does.
				csrDER, err := x509.CreateCertificateRequest(rand.Reader, new(x509.CertificateRequest), key)
				require.NoError(t, err)
				csr, err := x509.ParseCertificateRequest(csrDER)
				require.NoError(t, err)
				require.NoError(t, csr.CheckSignature())

				chain, err := signer.SignIdentity(t.Context(), &SignRequest{
					PublicKey:   csr.PublicKey,
					TrustDomain: "test.example.com",
					Namespace:   "my-namespace",
					AppID:       "my-app-id",
				})
				require.NoError(t, err)
				require.Len(t, chain, 2)
				assert.Equal(t, expSigAlg, chain[0].SignatureAlgorithm)
				assert.Equal(t, leafAlg.String(), publicKeyAlgorithm(chain[0].PublicKey))

				roots := x509.NewCertPool()
				require.True(t, roots.AppendCertsFromPEM(signer.TrustAnchors()))
				ints := x509.NewCertPool()
				ints.AddCert(chain[1])
				_, err = chain[0].Verify(x509.VerifyOptions{
					Roots:         roots,
					Intermediates: ints,
					KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
				})
				require.NoError(t, err)
			})
		}
	}

	t.Run("JWT issuing works with an ML-DSA CA and keeps an RSA JWT key", func(t *testing.T) {
		signer := newCA(t, spiffe.KeyAlgorithmMLDSA65, true)
		imp := signer.(*ca)
		assert.IsType(t, new(mldsa.PrivateKey), imp.bundle.X509.IssKey)
		assert.IsType(t, new(rsa.PrivateKey), imp.bundle.JWT.SigningKey)

		token, err := signer.Generate(t.Context(), &jwt.Request{
			TrustDomain: spiffeid.RequireTrustDomainFromString("test.example.com"),
			Audiences:   []string{"test.example.com"},
			Namespace:   "my-namespace",
			AppID:       "my-app-id",
			TTL:         time.Minute,
		})
		require.NoError(t, err)
		assert.NotEmpty(t, token)
	})
}

func TestUsesMLDSA(t *testing.T) {
	for alg, exp := range map[spiffe.KeyAlgorithm]bool{
		spiffe.KeyAlgorithmEd25519: false,
		spiffe.KeyAlgorithmMLDSA65: true,
	} {
		bndle, err := ca_bundle.GenerateX509(ca_bundle.OptionsX509{KeyAlgorithm: alg, TrustDomain: "test.example.com"})
		require.NoError(t, err)
		assert.Equal(t, exp, usesMLDSA(bndle.IssChain))
	}

	t.Run("a classical issuer signed by an ML-DSA root", func(t *testing.T) {
		rootKey, err := spiffe.GenerateKey(spiffe.KeyAlgorithmMLDSA87)
		require.NoError(t, err)
		bndle, err := ca_bundle.GenerateX509(ca_bundle.OptionsX509{X509RootKey: rootKey, TrustDomain: "test.example.com"})
		require.NoError(t, err)
		assert.True(t, usesMLDSA(bndle.IssChain))
	})
}

func TestSignIdentity(t *testing.T) {
	t.Run("singing identity should return a signed certificate with chain", func(t *testing.T) {
		dir := t.TempDir()
		rootCertPath := filepath.Join(dir, "root.cert")
		issuerCertPath := filepath.Join(dir, "issuer.cert")
		issuerKeyPath := filepath.Join(dir, "issuer.key")
		config := config.Config{
			RootCertPath:   rootCertPath,
			IssuerCertPath: issuerCertPath,
			IssuerKeyPath:  issuerKeyPath,
		}

		rootPEM, rootCrt, _, rootPK := genCrt(t, "root", nil, nil)
		rootPEM2, _, _, _ := genCrt(t, "root2", nil, nil)
		int1PEM, int1Crt, _, int1PK := genCrt(t, "int1", rootCrt, rootPK)
		int2PEM, int2Crt, int2PKPEM, _ := genCrt(t, "int2", int1Crt, int1PK)

		//nolint:gocritic
		rootFileContents := append(rootPEM, rootPEM2...)
		//nolint:gocritic
		issuerFileContents := append(int2PEM, int1PEM...)
		issuerKeyFileContents := int2PKPEM

		require.NoError(t, os.WriteFile(rootCertPath, rootFileContents, 0o600))
		require.NoError(t, os.WriteFile(issuerCertPath, issuerFileContents, 0o600))
		require.NoError(t, os.WriteFile(issuerKeyPath, issuerKeyFileContents, 0o600))

		ca, err := New(t.Context(), config)
		require.NoError(t, err)

		clientPK, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)

		clientCert, err := ca.SignIdentity(t.Context(), &SignRequest{
			PublicKey:   clientPK.Public(),
			TrustDomain: "example.test.dapr.io",
			Namespace:   "my-test-namespace",
			AppID:       "my-app-id",
			DNS:         []string{"my-app-id.my-test-namespace.svc.cluster.local", "example.com"},
		})
		require.NoError(t, err)

		require.Len(t, clientCert, 3)
		assert.Equal(t, clientCert[1], int2Crt)
		assert.Equal(t, clientCert[2], int1Crt)

		assert.Len(t, clientCert[0].DNSNames, 2)
		assert.ElementsMatch(t, clientCert[0].DNSNames, []string{"my-app-id.my-test-namespace.svc.cluster.local", "example.com"})

		require.Len(t, clientCert[0].URIs, 1)
		assert.Equal(t, "spiffe://example.test.dapr.io/ns/my-test-namespace/my-app-id", clientCert[0].URIs[0].String())

		require.NoError(t, clientCert[0].CheckSignatureFrom(int2Crt))

		_, ok, err := images.FromExtensions(clientCert[0].Extensions)
		require.NoError(t, err)
		assert.False(t, ok, "certificate should not contain the container images extension")
	})

	t.Run("signing identity with container images should embed the extension", func(t *testing.T) {
		dir := t.TempDir()
		rootCertPath := filepath.Join(dir, "root.cert")
		issuerCertPath := filepath.Join(dir, "issuer.cert")
		issuerKeyPath := filepath.Join(dir, "issuer.key")
		config := config.Config{
			RootCertPath:   rootCertPath,
			IssuerCertPath: issuerCertPath,
			IssuerKeyPath:  issuerKeyPath,
		}

		rootPEM, rootCrt, _, rootPK := genCrt(t, "root", nil, nil)
		int1PEM, int1Crt, int1PKPEM, _ := genCrt(t, "int1", rootCrt, rootPK)

		require.NoError(t, os.WriteFile(rootCertPath, rootPEM, 0o600))
		require.NoError(t, os.WriteFile(issuerCertPath, int1PEM, 0o600))
		require.NoError(t, os.WriteFile(issuerKeyPath, int1PKPEM, 0o600))

		ca, err := New(t.Context(), config)
		require.NoError(t, err)

		clientPK, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)

		imgs := []images.ContainerImage{
			{Role: images.RoleDaprd, ContainerName: "daprd", Image: "ghcr.io/dapr/daprd:1.16.0", Digest: "sha256:aaa"},
			{Role: images.RoleApp, ContainerName: "app", Image: "docker.io/library/myapp:v2"},
		}

		clientCert, err := ca.SignIdentity(t.Context(), &SignRequest{
			PublicKey:       clientPK.Public(),
			TrustDomain:     "example.test.dapr.io",
			Namespace:       "my-test-namespace",
			AppID:           "my-app-id",
			ContainerImages: imgs,
		})
		require.NoError(t, err)

		require.NoError(t, clientCert[0].CheckSignatureFrom(int1Crt))

		got, ok, err := images.FromExtensions(clientCert[0].Extensions)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, imgs, got)

		for _, ext := range clientCert[0].Extensions {
			if ext.Id.Equal(images.OIDContainerImages) {
				assert.False(t, ext.Critical)
			}
		}
		assert.Empty(t, clientCert[0].UnhandledCriticalExtensions)
	})

	t.Run("signing identity with a TTL should replace the workload certificate TTL", func(t *testing.T) {
		dir := t.TempDir()
		rootCertPath := filepath.Join(dir, "root.cert")
		issuerCertPath := filepath.Join(dir, "issuer.cert")
		issuerKeyPath := filepath.Join(dir, "issuer.key")
		config := config.Config{
			RootCertPath:    rootCertPath,
			IssuerCertPath:  issuerCertPath,
			IssuerKeyPath:   issuerKeyPath,
			WorkloadCertTTL: 24 * time.Hour,
		}

		rootPEM, rootCrt, _, rootPK := genCrt(t, "root", nil, nil)
		int1PEM, _, int1PKPEM, _ := genCrt(t, "int1", rootCrt, rootPK)

		require.NoError(t, os.WriteFile(rootCertPath, rootPEM, 0o600))
		require.NoError(t, os.WriteFile(issuerCertPath, int1PEM, 0o600))
		require.NoError(t, os.WriteFile(issuerKeyPath, int1PKPEM, 0o600))

		ca, err := New(t.Context(), config)
		require.NoError(t, err)

		clientPK, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)

		for name, tc := range map[string]struct {
			ttl  *time.Duration
			want time.Duration
		}{
			"no TTL":   {nil, 24 * time.Hour},
			"one hour": {ptr.Of(time.Hour), time.Hour},
			"two days": {ptr.Of(48 * time.Hour), 48 * time.Hour},
		} {
			t.Run(name, func(t *testing.T) {
				clientCert, err := ca.SignIdentity(t.Context(), &SignRequest{
					PublicKey:   clientPK.Public(),
					TrustDomain: "example.test.dapr.io",
					Namespace:   "my-test-namespace",
					AppID:       "my-app-id",
					TTLOverride: tc.ttl,
				})
				require.NoError(t, err)
				assert.WithinDuration(t, time.Now().Add(tc.want), clientCert[0].NotAfter, time.Minute)
			})
		}
	})

	t.Run("signing identity should add the requested extensions", func(t *testing.T) {
		dir := t.TempDir()
		rootCertPath := filepath.Join(dir, "root.cert")
		issuerCertPath := filepath.Join(dir, "issuer.cert")
		issuerKeyPath := filepath.Join(dir, "issuer.key")
		config := config.Config{
			RootCertPath:    rootCertPath,
			IssuerCertPath:  issuerCertPath,
			IssuerKeyPath:   issuerKeyPath,
			WorkloadCertTTL: 24 * time.Hour,
		}

		rootPEM, rootCrt, _, rootPK := genCrt(t, "root", nil, nil)
		int1PEM, _, int1PKPEM, _ := genCrt(t, "int1", rootCrt, rootPK)

		require.NoError(t, os.WriteFile(rootCertPath, rootPEM, 0o600))
		require.NoError(t, os.WriteFile(issuerCertPath, int1PEM, 0o600))
		require.NoError(t, os.WriteFile(issuerKeyPath, int1PKPEM, 0o600))

		ca, err := New(t.Context(), config)
		require.NoError(t, err)

		clientPK, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)

		custom := pkix.Extension{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 99999, 1}, Value: []byte{0x05, 0x00}}

		for name, tc := range map[string]struct {
			ext     pkix.Extension
			wantErr string
		}{
			"custom extension":           {custom, ""},
			"critical custom extension":  {pkix.Extension{Id: custom.Id, Critical: true, Value: custom.Value}, "must not be critical"},
			"subject alternative name":   {pkix.Extension{Id: asn1.ObjectIdentifier{2, 5, 29, 17}, Value: []byte{0x30, 0x00}}, "is reserved for the CA"},
			"certificate extension arc":  {pkix.Extension{Id: asn1.ObjectIdentifier{2, 5, 29}, Value: []byte{0x30, 0x00}}, "is reserved for the CA"},
			"container images extension": {pkix.Extension{Id: images.OIDContainerImages, Value: []byte{0x30, 0x00}}, "is reserved for the CA"},
		} {
			t.Run(name, func(t *testing.T) {
				clientCert, err := ca.SignIdentity(t.Context(), &SignRequest{
					PublicKey:   clientPK.Public(),
					TrustDomain: "example.test.dapr.io",
					Namespace:   "my-test-namespace",
					AppID:       "my-app-id",
					Extensions:  []pkix.Extension{tc.ext},
				})
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					return
				}
				require.NoError(t, err)
				assert.Contains(t, clientCert[0].Extensions, tc.ext)
				require.Len(t, clientCert[0].URIs, 1)
				assert.Equal(t, "spiffe://example.test.dapr.io/ns/my-test-namespace/my-app-id", clientCert[0].URIs[0].String())
			})
		}
	})
}
