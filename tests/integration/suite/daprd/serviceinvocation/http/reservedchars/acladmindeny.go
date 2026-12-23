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

package reservedchars

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"google.golang.org/protobuf/types/known/anypb"

	configapi "github.com/dapr/dapr/pkg/apis/configuration/v1alpha1"
	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	procdaprd "github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	grpcapp "github.com/dapr/dapr/tests/integration/framework/process/grpc/app"
	"github.com/dapr/dapr/tests/integration/framework/process/kubernetes"
	"github.com/dapr/dapr/tests/integration/framework/process/operator"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(acladmindeny))
}

// acladmindeny checks that deny rules apply to a method with a trailing
// slash (dapr/dapr#7686), with a default allow policy. Each caller has one
// rule: callerExact denies /admin and callerWildcard denies only /admin/*,
// so a match by the exact rule cannot hide a miss by the wildcard rule. The
// callee is a gRPC app, so the ACL matches the operation literally.
type acladmindeny struct {
	callerExact    *procdaprd.Daprd
	callerWildcard *procdaprd.Daprd
	callee         *procdaprd.Daprd
	adminHits      *atomic.Int64
}

func (r *acladmindeny) Setup(t *testing.T) []framework.Option {
	var adminHits atomic.Int64
	r.adminHits = &adminHits

	onInvoke := func(ctx context.Context, in *commonv1.InvokeRequest) (*commonv1.InvokeResponse, error) {
		if strings.HasPrefix(in.GetMethod(), "admin") {
			adminHits.Add(1)
		}
		return &commonv1.InvokeResponse{
			Data: &anypb.Any{Value: []byte(in.GetMethod())},
		}, nil
	}
	srv := grpcapp.New(t, grpcapp.WithOnInvokeFn(onInvoke))

	sen := sentry.New(t)
	bundle := sen.CABundle()
	taFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(taFile, bundle.X509.TrustAnchors, 0o600))

	pl := placement.New(t,
		placement.WithEnableTLS(true),
		placement.WithTrustAnchorsFile(taFile),
		placement.WithSentryAddress(sen.Address()),
	)
	sch := scheduler.New(t,
		scheduler.WithSentry(sen),
		scheduler.WithID("dapr-scheduler-server-0"),
	)

	callerExactID := uuid.New().String()
	callerWildcardID := uuid.New().String()
	calleeID := uuid.New().String()

	policy := func(appID, operation string) configapi.AppPolicySpec {
		return configapi.AppPolicySpec{
			AppName:       appID,
			DefaultAction: "allow",
			TrustDomain:   "public",
			Namespace:     "default",
			AppOperationActions: []configapi.AppOperationAction{
				{Operation: operation, HTTPVerb: []string{"*"}, Action: "deny"},
			},
		}
	}

	cnf := configapi.Configuration{
		TypeMeta:   metav1.TypeMeta{APIVersion: "dapr.io/v1alpha1", Kind: "Configuration"},
		ObjectMeta: metav1.ObjectMeta{Name: "acl-admin-deny-config", Namespace: "default"},
		Spec: configapi.ConfigurationSpec{
			NameResolutionSpec: procdaprd.NameResolutionSpec(t),
			MTLSSpec: &configapi.MTLSSpec{
				ControlPlaneTrustDomain: "localhost",
				SentryAddress:           sen.Address(),
			},
			AccessControlSpec: &configapi.AccessControlSpec{
				DefaultAction: "allow",
				TrustDomain:   "public",
				AppPolicies: []configapi.AppPolicySpec{
					policy(callerExactID, "/admin"),
					policy(callerWildcardID, "/admin/*"),
				},
			},
		},
	}

	kubeapi := kubernetes.New(t,
		kubernetes.WithBaseOperatorAPI(t,
			spiffeid.RequireTrustDomainFromString("localhost"),
			"default",
			sen.Port(),
		),
		kubernetes.WithDaprPods(t, "default", map[string]string{
			callerExactID:    "acl-admin-deny-config",
			callerWildcardID: "acl-admin-deny-config",
			calleeID:         "acl-admin-deny-config",
		}),
		kubernetes.WithClusterDaprConfigurationList(t, &configapi.ConfigurationList{
			TypeMeta: metav1.TypeMeta{APIVersion: "dapr.io/v1alpha1", Kind: "ConfigurationList"},
			Items:    []configapi.Configuration{cnf},
		}),
	)

	op := operator.New(t,
		operator.WithNamespace("default"),
		operator.WithKubeconfigPath(kubeapi.KubeconfigPath(t)),
		operator.WithTrustAnchorsFile(sen.TrustAnchorsFile(t)),
	)

	daprdOpts := func(extra ...procdaprd.Option) []procdaprd.Option {
		opts := []procdaprd.Option{
			procdaprd.WithConfigs("acl-admin-deny-config"),
			procdaprd.WithExecOptions(exec.WithEnvVars(t, "DAPR_TRUST_ANCHORS", string(bundle.X509.TrustAnchors))),
			procdaprd.WithSentryAddress(sen.Address()),
			procdaprd.WithEnableMTLS(true),
			procdaprd.WithMode("kubernetes"),
			procdaprd.WithPlacementAddresses(pl.Address()),
			procdaprd.WithSchedulerAddresses(sch.Address()),
			procdaprd.WithControlPlaneAddress(op.Address()),
			procdaprd.WithDisableK8sSecretStore(true),
			procdaprd.WithNamespace("default"),
		}
		return append(opts, extra...)
	}

	r.callee = procdaprd.New(t, daprdOpts(
		procdaprd.WithAppID(calleeID),
		procdaprd.WithAppProtocol("grpc"),
		procdaprd.WithAppPort(srv.Port(t)),
	)...)
	r.callerExact = procdaprd.New(t, daprdOpts(procdaprd.WithAppID(callerExactID))...)
	r.callerWildcard = procdaprd.New(t, daprdOpts(procdaprd.WithAppID(callerWildcardID))...)

	return []framework.Option{
		framework.WithProcesses(srv, sen, kubeapi, pl, sch, op, r.callee, r.callerExact, r.callerWildcard),
	}
}

func (r *acladmindeny) Run(t *testing.T, ctx context.Context) {
	r.callerExact.WaitUntilRunning(t, ctx)
	r.callerWildcard.WaitUntilRunning(t, ctx)
	r.callee.WaitUntilRunning(t, ctx)

	httpClient := client.HTTP(t)

	invoke := func(t *testing.T, caller *procdaprd.Daprd, method string) (string, int) {
		t.Helper()
		url := fmt.Sprintf("http://localhost:%d/v1.0/invoke/%s/method/%s", caller.HTTPPort(), r.callee.AppID(), method)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return string(b), resp.StatusCode
	}

	for name, test := range map[string]struct {
		caller *procdaprd.Daprd
		status map[string]int
	}{
		"deny /admin": {
			caller: r.callerExact,
			status: map[string]int{
				"public":        http.StatusOK,
				"admin":         http.StatusForbidden,
				"admin/":        http.StatusForbidden,
				"admin/secret/": http.StatusForbidden,
				// Decodes to "../admin/", which normalizes to "admin/".
				"..%2Fadmin/": http.StatusForbidden,
			},
		},
		"deny /admin/* only": {
			caller: r.callerWildcard,
			status: map[string]int{
				"public/":       http.StatusOK,
				"admin":         http.StatusForbidden,
				"admin/":        http.StatusForbidden,
				"admin/secret":  http.StatusForbidden,
				"admin/secret/": http.StatusForbidden,
				// Decodes to "../admin/secret/", which normalizes to "admin/secret/".
				"..%2Fadmin/secret/": http.StatusForbidden,
				"admin/../public/":   http.StatusOK,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for method, status := range test.status {
				body, got := invoke(t, test.caller, method)
				assert.Equalf(t, status, got, "method %q, response: %s", method, body)
			}
		})
	}

	assert.Equalf(t, int64(0), r.adminHits.Load(), "callee received an admin method %d times", r.adminHits.Load())
}
