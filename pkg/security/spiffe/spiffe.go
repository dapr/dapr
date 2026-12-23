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

package spiffe

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/spiffe/go-spiffe/v2/spiffegrpc/grpccredentials"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/svid/x509svid"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

// Parsed is a parsed SPIFFE ID according to the Dapr SPIFFE ID path format.
type Parsed struct {
	id spiffeid.ID

	namespace string
	appID     string
}

// FromGRPCContext parses the SPIFFE ID of the peer's leaf certificate.
// ok is false only when the connection has no TLS peer certificate (mTLS is
// off). A peer certificate without a usable Dapr SPIFFE ID is an error.
// The certificate is not verified here, so this must only be called behind
// credentials which verify the peer, such as
// security.Handler.GRPCServerOptionMTLS. go-spiffe verifies with
// InsecureSkipVerify and VerifyPeerCertificate, so State.VerifiedChains is
// always empty and PeerCertificates[0] is the leaf it verified.
// TLSInfo.SPIFFEID is not used: grpc leaves it nil for IDs that go-spiffe
// accepts, such as a trust domain longer than 255 bytes.
func FromGRPCContext(ctx context.Context) (*Parsed, bool, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, false, nil
	}

	var id spiffeid.ID
	if info, isTLS := p.AuthInfo.(credentials.TLSInfo); isTLS {
		if len(info.State.PeerCertificates) == 0 {
			return nil, false, nil
		}
		var err error
		id, err = x509svid.IDFromCert(info.State.PeerCertificates[0])
		if err != nil {
			return nil, false, fmt.Errorf("invalid peer certificate: %w", err)
		}
	} else if id, ok = grpccredentials.PeerIDFromPeer(p); !ok {
		// go-spiffe's credentials wrapper is still used by the dapr/kit test PKI.
		return nil, false, nil
	}

	parsed, err := FromID(id)
	if err != nil {
		return nil, false, err
	}

	return parsed, true, nil
}

// FromID parses a SPIFFE ID according to the Dapr SPIFFE ID path format.
func FromID(id spiffeid.ID) (*Parsed, error) {
	split := strings.Split(id.Path(), "/")
	// Don't force match of 4 segments, since we may want to add more identifiers
	// to the path in future which would otherwise break backwards compat.
	if len(split) < 4 || split[0] != "" || split[1] != "ns" {
		return nil, fmt.Errorf("malformed SPIFFE ID: %s", id.String())
	}

	if len(split[2]) == 0 || len(split[3]) == 0 {
		return nil, fmt.Errorf("malformed SPIFFE ID: %s", id.String())
	}

	return &Parsed{
		id:        id,
		namespace: split[2],
		appID:     split[3],
	}, nil
}

// FromStrings builds a Dapr SPIFFE ID with the given namespace and app ID in
// the given Trust Domain.
func FromStrings(td spiffeid.TrustDomain, namespace, appID string) (*Parsed, error) {
	if len(td.String()) == 0 || len(namespace) == 0 || len(appID) == 0 {
		return nil, errors.New("malformed SPIFFE ID")
	}

	id, err := spiffeid.FromSegments(td, "ns", namespace, appID)
	if err != nil {
		return nil, err
	}

	return &Parsed{
		id:        id,
		namespace: namespace,
		appID:     appID,
	}, nil
}

func (p *Parsed) TrustDomain() spiffeid.TrustDomain {
	if p == nil {
		return spiffeid.TrustDomain{}
	}
	return p.id.TrustDomain()
}

func (p *Parsed) AppID() string {
	if p == nil {
		return ""
	}
	return p.appID
}

func (p *Parsed) Namespace() string {
	if p == nil {
		return ""
	}
	return p.namespace
}

func (p *Parsed) URL() *url.URL {
	if p == nil {
		return new(url.URL)
	}
	return p.id.URL()
}
