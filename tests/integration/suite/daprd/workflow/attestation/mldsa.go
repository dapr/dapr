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

package attestation

import (
	"context"
	"crypto/x509"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/framework/process/sqlite"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api/protos"
	dworkflow "github.com/dapr/durabletask-go/workflow"
)

func init() {
	suite.Register(new(mldsa))
}

// mldsa runs a child workflow across two apps with different workload key
// algorithms under an ML-DSA-65 Sentry CA: the parent app has an ML-DSA-65
// key, the child app the default ECDSA P-384 key. The child calls an activity
// back on the parent app, so each app verifies an attestation made with the
// other app's key algorithm.
type mldsa struct {
	sentry *sentry.Sentry
	db     *sqlite.SQLite
	parent *daprd.Daprd
	child  *daprd.Daprd
}

func (m *mldsa) Setup(t *testing.T) []framework.Option {
	m.sentry = sentry.New(t, sentry.WithCAKeyAlgorithm("mldsa65"))
	m.db = sqlite.New(t,
		sqlite.WithActorStateStore(true),
		sqlite.WithCreateStateTables(),
	)
	place := placement.New(t, placement.WithSentry(t, m.sentry))
	sched := scheduler.New(t, scheduler.WithSentry(m.sentry), scheduler.WithID("dapr-scheduler-server-0"))

	newDaprd := func(opts ...daprd.Option) *daprd.Daprd {
		return daprd.New(t, append([]daprd.Option{
			daprd.WithSentry(t, m.sentry),
			daprd.WithPlacementAddresses(place.Address()),
			daprd.WithScheduler(sched),
			daprd.WithResourceFiles(m.db.GetComponent(t)),
			daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: attest-on
spec:
  features:
  - name: WorkflowHistorySigning
    enabled: true
`),
		}, opts...)...)
	}
	m.parent = newDaprd(daprd.WithAppID("attest-mldsa-parent"), daprd.WithWorkloadKeyAlgorithm("mldsa65"))
	m.child = newDaprd(daprd.WithAppID("attest-mldsa-child"))

	return []framework.Option{
		framework.WithProcesses(m.sentry, m.db, place, sched, m.parent, m.child),
	}
}

func (m *mldsa) Run(t *testing.T, ctx context.Context) {
	m.parent.WaitUntilRunning(t, ctx)
	m.child.WaitUntilRunning(t, ctx)

	regParent := dworkflow.NewRegistry()
	regParent.AddWorkflowN("mldsa-parent", func(ctx *dworkflow.WorkflowContext) (any, error) {
		var out string
		err := ctx.CallChildWorkflow("mldsa-child",
			dworkflow.WithChildWorkflowAppID(m.child.AppID()),
			dworkflow.WithChildWorkflowInput("ping"),
		).Await(&out)
		return out, err
	})
	regParent.AddActivityN("mldsa-act", func(ctx dworkflow.ActivityContext) (any, error) {
		return "pong", nil
	})

	regChild := dworkflow.NewRegistry()
	regChild.AddWorkflowN("mldsa-child", func(ctx *dworkflow.WorkflowContext) (any, error) {
		var out string
		err := ctx.CallActivity("mldsa-act", dworkflow.WithActivityAppID(m.parent.AppID())).Await(&out)
		return out, err
	})

	parentClient := dworkflow.NewClientWithLogger(m.parent.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, parentClient.StartWorker(ctx, regParent))
	childClient := dworkflow.NewClientWithLogger(m.child.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, childClient.StartWorker(ctx, regChild))

	id, err := parentClient.ScheduleWorkflow(ctx, "mldsa-parent")
	require.NoError(t, err)
	meta, err := parentClient.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, dworkflow.StatusCompleted, meta.RuntimeStatus)

	ec := protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_ECDSA_SHA256_ASN1
	ml := protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_MLDSA65
	trust := m.sentry.CABundle().X509.TrustAnchors

	childID := fworkflow.ChildInstanceIDFromHistory(t, ctx, m.db, id)
	require.NotEmpty(t, childID)

	for _, tc := range []struct {
		instanceID string
		appID      string
		own        protos.SignatureAlgorithm
	}{
		{instanceID: id, appID: m.parent.AppID(), own: ml},
		{instanceID: childID, appID: m.child.AppID(), own: ec},
	} {
		fworkflow.VerifySignatureChain(t, ctx, m.db, tc.instanceID, trust)
		fworkflow.VerifyCertAppID(t, ctx, m.db, tc.instanceID, tc.appID)
		for i, got := range fworkflow.SignatureAlgorithms(t, ctx, m.db, tc.instanceID) {
			assert.Equal(t, tc.own, got, "%s signature %d", tc.appID, i)
		}
		fworkflow.AssertSignerCertificateStripped(t, ctx, m.db, tc.instanceID)
	}

	childAtts := fworkflow.ChildCompletionAttestations(t, ctx, m.db, id)
	require.Len(t, childAtts, 1)
	assert.Equal(t, ec, childAtts[0].GetAlgorithm())
	assertExtCertKey(t, fworkflow.ReadExtSigCerts(t, ctx, m.db, id), x509.ECDSA)

	actAtts := fworkflow.ActivityCompletionAttestations(t, ctx, m.db, childID)
	require.Len(t, actAtts, 1)
	assert.Equal(t, ml, actAtts[0].GetAlgorithm())
	assertExtCertKey(t, fworkflow.ReadExtSigCerts(t, ctx, m.db, childID), x509.MLDSA)
}

// assertExtCertKey checks that the only absorbed foreign signing certificate
// has a leaf key of the given algorithm.
func assertExtCertKey(t *testing.T, certs []*protos.ExternalSigningCertificate, alg x509.PublicKeyAlgorithm) {
	t.Helper()
	require.Len(t, certs, 1)
	parsed, err := x509.ParseCertificates(certs[0].GetCertificate())
	require.NoError(t, err)
	assert.Equal(t, alg, parsed[0].PublicKeyAlgorithm)
}
