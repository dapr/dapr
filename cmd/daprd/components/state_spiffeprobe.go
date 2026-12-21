//go:build state_spiffeprobe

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

package components

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	contribstate "github.com/dapr/components-contrib/state"
	inmemory "github.com/dapr/components-contrib/state/in-memory"
	stateLoader "github.com/dapr/dapr/pkg/components/state"
	spiffecontext "github.com/dapr/kit/crypto/spiffe/context"
	"github.com/dapr/kit/logger"
)

// spiffeProbeStore is an integration-test-only state store that reports, via its
// Get response, whether the workload's SPIFFE identity (the X.509 and JWT SVID
// sources) reached the component operation context — letting a test assert the
// injection end-to-end through the real daprd binary.
//
// It is gated behind the state_spiffeprobe build tag, set only for the
// integration-test daprd binary and never for a released flavor, so it is never
// shipped. It embeds the in-memory store to satisfy the full state.Store
// interface for free, overriding only Get.
type spiffeProbeStore struct {
	contribstate.Store
}

// SpiffeProbeX509KeyTypeKey is the key whose Get returns the Go type of the
// X.509 SVID private key, followed by the curve name for ECDSA keys (for
// example "*ecdsa.PrivateKey P-384"). daprd prefixes keys with the app ID, so
// it is matched as a suffix.
const SpiffeProbeX509KeyTypeKey = "x509-key-type"

// Get reports which SVID sources are present in ctx, ignoring any stored value.
func (s *spiffeProbeStore) Get(ctx context.Context, req *contribstate.GetRequest) (*contribstate.GetResponse, error) {
	if strings.HasSuffix(req.Key, SpiffeProbeX509KeyTypeKey) {
		source, ok := spiffecontext.X509From(ctx)
		if !ok {
			return nil, errors.New("no X.509 SVID source in the context")
		}
		svid, err := source.GetX509SVID()
		if err != nil {
			return nil, err
		}
		data := fmt.Appendf(nil, "%T", svid.PrivateKey)
		if key, ok := svid.PrivateKey.(*ecdsa.PrivateKey); ok {
			data = fmt.Appendf(data, " %s", key.Curve.Params().Name)
		}
		return &contribstate.GetResponse{Data: data}, nil
	}

	_, hasX509 := spiffecontext.X509From(ctx)
	_, hasJWT := spiffecontext.JWTFrom(ctx)
	_, hasJWTMinter := spiffecontext.JWTMinterFrom(ctx)
	data, err := json.Marshal(map[string]bool{"x509": hasX509, "jwt": hasJWT, "jwtMinter": hasJWTMinter})
	if err != nil {
		return nil, err
	}
	return &contribstate.GetResponse{Data: data}, nil
}

func init() {
	stateLoader.DefaultRegistry.RegisterComponent(func(log logger.Logger) contribstate.Store {
		return &spiffeProbeStore{Store: inmemory.NewInMemoryStateStore(log)}
	}, "spiffeprobe")
}
