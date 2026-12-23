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

package security

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/pkg/diagnostics"
	"github.com/dapr/dapr/pkg/healthz"
	"github.com/dapr/dapr/pkg/modes"
	"github.com/dapr/kit/concurrency"
	"github.com/dapr/kit/crypto/spiffe"
	spiffecontext "github.com/dapr/kit/crypto/spiffe/context"
	"github.com/dapr/kit/crypto/spiffe/signer"
	"github.com/dapr/kit/crypto/spiffe/trustanchors"
	"github.com/dapr/kit/crypto/spiffe/trustanchors/file"
	"github.com/dapr/kit/crypto/spiffe/trustanchors/static"
	"github.com/dapr/kit/logger"
)

var log = logger.NewLogger("dapr.runtime.security")

func init() {
	// jwx v3 rejects RSA keys under 2048 bits, and fails a whole JWKS that holds
	// one key it cannot parse. With these options small RSA keys parse, and a
	// key in a set that still cannot be parsed is kept as a jwk.UnsupportedKey,
	// so the rest of the set works. components-contrib's common/jwkcompat sets
	// the same options.
	jwk.Configure(
		jwk.WithMinRSAModulusBits(0),
		jwk.WithStrictKeySetParsing(false),
	)
}

// Handler implements middleware for client and server connection security.
//
//nolint:interfacebloat
type Handler interface {
	GRPCServerOptionMTLS() grpc.ServerOption
	GRPCServerOptionNoClientAuth() grpc.ServerOption
	GRPCDialOptionMTLSUnknownTrustDomain(ns, appID string) grpc.DialOption
	GRPCDialOptionMTLS(spiffeid.ID) grpc.DialOption

	TLSServerConfigNoClientAuth() *tls.Config
	NetListenerID(net.Listener, spiffeid.ID) net.Listener
	NetDialerID(context.Context, spiffeid.ID, time.Duration) func(network, addr string) (net.Conn, error)

	MTLSClientConfig(spiffeid.ID) *tls.Config

	ControlPlaneTrustDomain() spiffeid.TrustDomain
	ControlPlaneNamespace() string
	CurrentTrustAnchors(context.Context) ([]byte, error)
	WithSVIDContext(context.Context) context.Context
	// MintJWT mints a new JWT SVID for the audience from Sentry.
	MintJWT(ctx context.Context, audience string) (string, error)

	MTLSEnabled() bool
	ID() spiffeid.ID
	WatchTrustAnchors(context.Context, chan<- []byte)
	IdentityDir() *string

	// Signer returns a Signer for signing and verifying using the workload's
	// identity and trust anchors. Returns nil if mTLS is not enabled.
	Signer() *signer.Signer
}

// Provider is the security provider.
type Provider interface {
	Run(context.Context) error
	Handler(context.Context) (Handler, error)
}

// Options are the options for the security authenticator.
type Options struct {
	// SentryAddress is the network address of the sentry server.
	SentryAddress string

	// ControlPlaneTrustDomain is the trust domain of the control plane
	// components.
	ControlPlaneTrustDomain string

	// ControlPlaneNamespace is the dapr namespace of the control plane
	// components.
	ControlPlaneNamespace string

	// TrustAnchors is the X.509 PEM encoded CA certificates for this Dapr
	// installation. Cannot be used with TrustAnchorsFile. TrustAnchorsFile is
	// preferred so changes to the file are automatically picked up.
	TrustAnchors []byte

	// TrustAnchorsFile is the path to the X.509 PEM encoded CA certificates for
	// this Dapr installation. Prefer this over TrustAnchors so changes to the
	// file are automatically picked up. Cannot be used with TrustAnchors.
	TrustAnchorsFile *string

	// AppID is the application ID of this workload.
	AppID string

	// MTLS is true if mTLS is enabled.
	MTLSEnabled bool

	// OverrideCertRequestFn is used to override where certificates are requested
	// from. Default to an implementation requesting from Sentry.
	OverrideCertRequestFn spiffe.RequestSVIDFn

	// OverrideRequestNamespace is used to override the namespace used when
	// requesting certificates.
	OverrideRequestNamespace *string

	// OverrideTrustAnchors is used to override where trust anchors are requested
	// from.
	OverrideTrustAnchors trustanchors.Interface

	// Mode is the operation mode of this security instance (self-hosted or
	// Kubernetes).
	Mode modes.DaprMode

	// SentryTokenFile is an optional file containing the token to authenticate
	// to sentry.
	SentryTokenFile *string

	// Healthz is used to signal the health of the security provider.
	Healthz healthz.Healthz

	// WriteIdentityToFile is used to write the identity private key and
	// certificate chain to file. The certificate chain and private key will be
	// written to the `tls.cert` and `tls.key` files respectively in the given
	// directory.
	WriteIdentityToFile *string

	// JSONWebKeySet is the JSON Web Key Set for this Dapr installation. Cannot be
	// used with JSONWebKeySetFile or TrustAnchorsFile.
	JSONWebKeySet []byte

	// JSONWebKeySetFile is the path to the JSON Web Key Set for this Dapr
	// installation. Prefer this over JSONWebKeySet so changes to the file are
	// automatically picked up. Cannot be used with JSONWebKeySet or TrustAnchors.
	JSONWebKeySetFile *string

	// JwtAudiences is the list of JWT audiences to be included in the certificate request.
	JwtAudiences []string

	// KeyAlgorithm selects the algorithm used for the workload's private key.
	// When nil, defaults to spiffe.DefaultKeyAlgorithm. Set to a pointer to
	// an RSA algorithm for components whose certificates are consumed by
	// the Kubernetes API server (i.e. admission webhook serving), since some
	// cloud distributions reject Ed25519 keys for that purpose.
	KeyAlgorithm *spiffe.KeyAlgorithm
}

type provider struct {
	sec     *security
	running atomic.Bool
	htarget healthz.Target
	readyCh chan struct{}
}

// security implements the Security interface.
type security struct {
	controlPlaneTrustDomain spiffeid.TrustDomain
	controlPlaneNamespace   string

	trustAnchors trustanchors.Interface
	spiffe       *spiffe.SPIFFE
	id           spiffeid.ID
	mtls         bool

	identityDir      *string
	trustAnchorsFile *string
}

func New(ctx context.Context, opts Options) (Provider, error) {
	if err := checkUserIDGroupID(opts.Mode); err != nil {
		return nil, err
	}

	if len(opts.ControlPlaneTrustDomain) == 0 {
		return nil, errors.New("control plane trust domain is required")
	}

	htarget := opts.Healthz.AddTarget("security-provider")

	cptd, err := spiffeid.TrustDomainFromString(opts.ControlPlaneTrustDomain)
	if err != nil {
		return nil, fmt.Errorf("invalid control plane trust domain: %w", err)
	}

	// Always request certificates from Sentry if mTLS is enabled or running in
	// Kubernetes. In Kubernetes, Daprd always communicates mTLS with the control
	// plane.
	requestCerts := opts.MTLSEnabled || opts.Mode == modes.KubernetesMode
	var trustAnchors trustanchors.Interface
	if requestCerts {
		if err = checkHybridKeyExchange(); err != nil {
			return nil, err
		}

		trustAnchors = opts.OverrideTrustAnchors
		if trustAnchors == nil {
			if len(opts.TrustAnchors) > 0 && opts.TrustAnchorsFile != nil {
				return nil, errors.New("trust anchors cannot be specified in both TrustAnchors and TrustAnchorsFile")
			}

			if len(opts.TrustAnchors) == 0 && opts.TrustAnchorsFile == nil {
				return nil, errors.New("trust anchors are required")
			}

			if len(opts.JSONWebKeySet) > 0 && opts.JSONWebKeySetFile != nil {
				return nil, errors.New("json web key set cannot be specified in both JSONWebKeySet and JSONWebKeySetFile")
			}

			if len(opts.TrustAnchors) > 0 && opts.JSONWebKeySetFile != nil {
				return nil, errors.New("json web key set file cannot be used with trust anchors")
			}

			if len(opts.JSONWebKeySet) > 0 && opts.TrustAnchorsFile != nil {
				return nil, errors.New("trust anchors file cannot be used with json web key set")
			}

			switch {
			case len(opts.TrustAnchors) > 0:
				trustAnchors, err = static.From(static.Options{
					Anchors: opts.TrustAnchors,
					Jwks:    opts.JSONWebKeySet,
				})
				if err != nil {
					return nil, err
				}
			case opts.TrustAnchorsFile != nil:
				trustAnchors = file.From(file.Options{
					Log:      log,
					CAPath:   *opts.TrustAnchorsFile,
					JwksPath: opts.JSONWebKeySetFile,
				})
			}
		}
	}

	sec := &security{
		trustAnchors:            trustAnchors,
		mtls:                    opts.MTLSEnabled,
		controlPlaneTrustDomain: cptd,
		controlPlaneNamespace:   opts.ControlPlaneNamespace,
		identityDir:             opts.WriteIdentityToFile,
		trustAnchorsFile:        opts.TrustAnchorsFile,
	}

	if requestCerts {
		var reqFn spiffe.RequestSVIDFn
		var jwtReqFn spiffe.RequestJWTSVIDFn
		if opts.OverrideCertRequestFn != nil {
			reqFn = opts.OverrideCertRequestFn
		} else {
			reqFn, err = newRequestFn(opts, trustAnchors, cptd)
			if err != nil {
				return nil, err
			}
		}
		// The JWT request function dials Sentry with sec's X.509 SVID, which
		// is only read once the identity has been fetched. It is built even
		// when the certificate request is overridden, because the minted JWT
		// SVID only depends on that identity.
		jwtReqFn, err = newJWTRequestFn(opts, sec, cptd)
		if err != nil {
			return nil, err
		}
		sec.spiffe = spiffe.New(spiffe.Options{
			Log:                 log,
			RequestSVIDFn:       reqFn,
			RequestJWTSVIDFn:    jwtReqFn,
			WriteIdentityToFile: opts.WriteIdentityToFile,
			TrustAnchors:        trustAnchors,
			KeyAlgorithm:        opts.KeyAlgorithm,
		})
	} else {
		log.Warn("mTLS is disabled. Skipping certificate request and tls validation")
	}

	return &provider{
		htarget: htarget,
		readyCh: make(chan struct{}),
		sec:     sec,
	}, nil
}

// Run is a blocking function which starts the security provider, handling
// rotation of credentials.
func (p *provider) Run(ctx context.Context) error {
	defer p.htarget.NotReady()
	if !p.running.CompareAndSwap(false, true) {
		return errors.New("security provider already started")
	}

	// If spiffe has not been initialized, then just wait to exit.
	if p.sec.spiffe == nil {
		close(p.readyCh)
		p.htarget.Ready()
		<-ctx.Done()
		return nil
	}

	return concurrency.NewRunnerManager(
		func(ctx context.Context) error {
			// A shutdown that interrupts the identity fetch, for example a
			// signal while a SIGHUP restart starts, is not a failure: the
			// cancelled gRPC call does not wrap context.Canceled.
			if err := p.sec.spiffe.Run(ctx); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return err
			}
			return nil
		},
		p.sec.trustAnchors.Run,
		func(ctx context.Context) error {
			if err := p.sec.spiffe.Ready(ctx); err != nil {
				return err
			}
			id, err := p.sec.spiffe.X509SVIDSource().GetX509SVID()
			if err != nil {
				return err
			}
			p.sec.id = id.ID
			close(p.readyCh)
			diagnostics.DefaultMonitoring.MTLSInitCompleted()
			p.htarget.Ready()
			<-ctx.Done()
			return nil
		},
	).Run(ctx)
}

// Handler returns a ready handler from the security provider. Blocks until
// the provider is ready.
func (p *provider) Handler(ctx context.Context) (Handler, error) {
	select {
	case <-p.readyCh:
		return p.sec, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// GRPCDialOptionMTLS returns a gRPC dial option which instruments client
// authentication using the current signed client certificate.
func (s *security) GRPCDialOptionMTLS(appID spiffeid.ID) grpc.DialOption {
	// If source has not been initialized, then just return an insecure dial
	// option. We don't check on `mtls` here as we still want to use mTLS with
	// control plane peers when running in Kubernetes mode even if mTLS is
	// disabled.
	if s.spiffe == nil {
		return grpc.WithTransportCredentials(insecure.NewCredentials())
	}

	return grpc.WithTransportCredentials(
		credentials.NewTLS(hybridOnly(tlsconfig.MTLSClientConfig(s.spiffe.X509SVIDSource(), s.trustAnchors, tlsconfig.AuthorizeID(appID)))),
	)
}

// GRPCServerOptionMTLS returns a gRPC server option which instruments
// authentication of clients using the current trust anchors.
func (s *security) GRPCServerOptionMTLS() grpc.ServerOption {
	if !s.mtls {
		return grpc.Creds(insecure.NewCredentials())
	}

	return grpc.Creds(
		// TODO: It would be better if we could give a subset of trust domains in
		// which this server authorizes.
		credentials.NewTLS(hybridOnly(tlsconfig.MTLSServerConfig(s.spiffe.X509SVIDSource(), s.trustAnchors, tlsconfig.AuthorizeAny()))),
	)
}

// GRPCServerOptionNoClientAuth returns a gRPC server option which serves the
// current signed certificate. Clients may present a certificate but are not
// required to; a presented certificate is not verified, and is available to
// handlers through credentials.TLSInfo for them to verify.
func (s *security) GRPCServerOptionNoClientAuth() grpc.ServerOption {
	cfg := hybridOnly(tlsconfig.TLSServerConfig(s.spiffe.X509SVIDSource()))
	cfg.ClientAuth = tls.RequestClientCert
	return grpc.Creds(credentials.NewTLS(cfg))
}

// GRPCDialOptionMTLSUnknownTrustDomain returns a gRPC dial option which
// instruments client authentication using the current signed client
// certificate. Doesn't verify the servers trust domain, but does authorize the
// SPIFFE ID path.
// Used for clients which don't know the servers Trust Domain.
func (s *security) GRPCDialOptionMTLSUnknownTrustDomain(ns, appID string) grpc.DialOption {
	if !s.mtls {
		return grpc.WithTransportCredentials(insecure.NewCredentials())
	}

	expID := "/ns/" + ns + "/" + appID
	matcher := func(actual spiffeid.ID) error {
		if actual.Path() != expID {
			return fmt.Errorf("unexpected SPIFFE ID: %q", actual)
		}
		return nil
	}

	return grpc.WithTransportCredentials(
		credentials.NewTLS(hybridOnly(tlsconfig.MTLSClientConfig(s.spiffe.X509SVIDSource(), s.trustAnchors, tlsconfig.AdaptMatcher(matcher)))),
	)
}

// CurrentTrustAnchors returns the current trust anchors for this Dapr
// installation.
func (s *security) CurrentTrustAnchors(ctx context.Context) ([]byte, error) {
	if s.spiffe == nil {
		return nil, nil
	}

	return s.trustAnchors.CurrentTrustAnchors(ctx)
}

// WatchTrustAnchors watches for changes to the trust domains and returns the
// PEM encoded trust domain roots.
// Returns when the given context is canceled.
func (s *security) WatchTrustAnchors(ctx context.Context, trustAnchors chan<- []byte) {
	s.trustAnchors.Watch(ctx, trustAnchors)
}

// ControlPlaneTrustDomain returns the trust domain of the control plane.
func (s *security) ControlPlaneTrustDomain() spiffeid.TrustDomain {
	return s.controlPlaneTrustDomain
}

// ControlPlaneNamespace returns the dapr namespace of the control plane.
func (s *security) ControlPlaneNamespace() string {
	return s.controlPlaneNamespace
}

// TLSServerConfigNoClientAuth returns a TLS server config which instruments
// using the current signed server certificate. Authorizes client certificate
// chains against the trust anchors.
func (s *security) TLSServerConfigNoClientAuth() *tls.Config {
	return tlsconfig.TLSServerConfig(s.spiffe.X509SVIDSource())
}

// NetListenerID returns a mTLS net listener which instruments using the
// current signed server certificate. Authorizes client matches against the
// given SPIFFE ID.
func (s *security) NetListenerID(lis net.Listener, id spiffeid.ID) net.Listener {
	if !s.mtls {
		return lis
	}
	return tls.NewListener(lis,
		hybridOnly(tlsconfig.MTLSServerConfig(s.spiffe.X509SVIDSource(), s.trustAnchors, tlsconfig.AuthorizeID(id))),
	)
}

// NetDialerID returns a mTLS net dialer which instruments using the current
// signed client certificate. Authorizes server matches against the given
// SPIFFE ID.
func (s *security) NetDialerID(ctx context.Context, spiffeID spiffeid.ID, timeout time.Duration) func(string, string) (net.Conn, error) {
	dial := (&net.Dialer{Timeout: timeout}).DialContext
	if s.mtls {
		dial = (&tls.Dialer{
			NetDialer: &net.Dialer{Timeout: timeout},
			Config:    hybridOnly(tlsconfig.MTLSClientConfig(s.spiffe.X509SVIDSource(), s.trustAnchors, tlsconfig.AuthorizeID(spiffeID))),
		}).DialContext
	}
	return func(network, addr string) (net.Conn, error) {
		return dial(ctx, network, addr)
	}
}

// MTLSEnabled returns true if mTLS is enabled.
func (s *security) MTLSEnabled() bool {
	return s.mtls
}

// MTLSClientConfig returns a mTLS client config
func (s *security) MTLSClientConfig(id spiffeid.ID) *tls.Config {
	if !s.mtls {
		return nil
	}

	return hybridOnly(tlsconfig.MTLSClientConfig(s.spiffe.X509SVIDSource(), s.trustAnchors, tlsconfig.AuthorizeID(id)))
}

// hybridGroups are all hybrid groups Go supports, so a peer which prefers a
// NIST curve hybrid can still negotiate. A variable so tests can make the
// startup probe fail.
var hybridGroups = []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024}

// hybridOnly restricts a Dapr to Dapr TLS config to TLS 1.3 with a
// post-quantum hybrid key exchange.
func hybridOnly(cfg *tls.Config) *tls.Config {
	groups := hybridGroups
	cfg.MinVersion = tls.VersionTLS13
	cfg.CurvePreferences = groups
	// Go only reports "handshake failure" to both sides, so say why here.
	cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		tls13 := slices.Contains(hello.SupportedVersions, tls.VersionTLS13)
		if !tls13 || !slices.ContainsFunc(hello.SupportedCurves, func(c tls.CurveID) bool { return slices.Contains(groups, c) }) {
			warnRefusedHello(hello, tls13)
		}
		return nil, nil
	}
	return cfg
}

// A refused ClientHello is logged before its sender is authenticated, so the
// warning is limited to one per interval and to the first groups offered.
var (
	refusedHelloLogInterval = 10 * time.Second
	lastRefusedHelloLog     atomic.Int64
)

const refusedHelloLogGroups = 16

func warnRefusedHello(hello *tls.ClientHelloInfo, tls13 bool) {
	now := time.Now().UnixNano()
	last := lastRefusedHelloLog.Load()
	if (last != 0 && now-last < int64(refusedHelloLogInterval)) || !lastRefusedHelloLog.CompareAndSwap(last, now) {
		return
	}

	groups, more := hello.SupportedCurves, ""
	if len(groups) > refusedHelloLogGroups {
		more = fmt.Sprintf(" and %d more", len(groups)-refusedHelloLogGroups)
		groups = groups[:refusedHelloLogGroups]
	}
	log.Warnf("Refusing TLS handshake from %s: Dapr mTLS requires TLS 1.3 with a post-quantum hybrid key exchange (peer built with Go 1.24 or later), peer offers TLS 1.3: %t, key exchange groups: %v%s. This warning is logged at most once every %s",
		hello.Conn.RemoteAddr(), tls13, groups, more, refusedHelloLogInterval)
}

// checkHybridKeyExchange handshakes with itself in memory to fail fast when
// this process cannot negotiate any hybrid group, for example a build whose
// crypto module does not offer them. Otherwise every mTLS connection fails
// later with a handshake error.
func checkHybridKeyExchange() error {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Minute)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return err
	}

	cliConn, srvConn := net.Pipe()
	defer cliConn.Close()
	defer srvConn.Close()
	go tls.Server(srvConn, hybridOnly(&tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})).Handshake()

	//nolint:gosec
	if err := tls.Client(cliConn, hybridOnly(&tls.Config{InsecureSkipVerify: true})).Handshake(); err != nil {
		return fmt.Errorf("mTLS requires TLS 1.3 with a post-quantum hybrid key exchange, which this process cannot negotiate: %w", err)
	}
	return nil
}

// CurrentNamespace returns the namespace of this workload.
func CurrentNamespace() string {
	namespace, ok := os.LookupEnv("NAMESPACE")
	if !ok {
		return "default"
	}
	return namespace
}

// CurrentNamespaceOrError returns the namespace of this workload. If current
// Namespace is not found, error.
func CurrentNamespaceOrError() (string, error) {
	namespace, ok := os.LookupEnv("NAMESPACE")
	if !ok {
		return "", errors.New("'NAMESPACE' environment variable not set")
	}

	if len(namespace) == 0 {
		return "", errors.New("'NAMESPACE' environment variable is empty")
	}

	return namespace, nil
}

// SentryID returns the SPIFFE ID of the sentry server.
func SentryID(sentryTrustDomain spiffeid.TrustDomain, sentryNamespace string) (spiffeid.ID, error) {
	sentryID, err := spiffeid.FromSegments(sentryTrustDomain, "ns", sentryNamespace, "dapr-sentry")
	if err != nil {
		return spiffeid.ID{}, fmt.Errorf("failed to parse sentry SPIFFE ID: %w", err)
	}

	return sentryID, nil
}

func (s *security) WithSVIDContext(ctx context.Context) context.Context {
	if s.spiffe == nil {
		return ctx
	}

	return spiffecontext.WithSpiffe(ctx, s.spiffe)
}

func (s *security) MintJWT(ctx context.Context, audience string) (string, error) {
	if s.spiffe == nil {
		return "", errors.New("SPIFFE JWT auth is configured but security is disabled")
	}
	minter := s.spiffe.JWTSVIDMinter()
	if minter == nil {
		return "", errors.New("minting SPIFFE JWT SVIDs is not configured")
	}
	svid, err := minter.MintJWTSVID(ctx, jwtsvid.Params{Audience: audience})
	if status.Code(err) == codes.Unimplemented {
		// Sentry is older than daprd and cannot mint on demand. Use the JWT SVID
		// it issued with the X.509 SVID, for an audience requested at startup
		// with --sentry-request-jwt-audiences.
		cached, ferr := s.spiffe.JWTSVIDSource().FetchJWTSVID(ctx, jwtsvid.Params{Audience: audience})
		if ferr != nil {
			return "", fmt.Errorf("failed to mint SPIFFE JWT SVID: %w, and no JWT SVID was issued at startup for the audience: %w", err, ferr)
		}
		return cached.Marshal(), nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to mint SPIFFE JWT SVID: %w", err)
	}
	return svid.Marshal(), nil
}

func (s *security) IdentityDir() *string {
	return s.identityDir
}

func (s *security) Signer() *signer.Signer {
	if s.spiffe == nil {
		return nil
	}
	return signer.New(s.spiffe.X509SVIDSource(), s.trustAnchors)
}

func (s *security) ID() spiffeid.ID {
	return s.id
}
