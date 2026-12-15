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

package signing

import (
	"context"
	"slices"
	"testing"
	"time"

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
	suite.Register(new(mldsarestart))
}

// mldsarestart starts a signed workflow on a daprd with the default ECDSA P-384
// workload key, restarts that daprd with an ML-DSA-65 key mid-workflow, and
// lets the workflow finish. The restarted daprd must verify the ECDSA P-384
// signatures when it loads the history and append ML-DSA-65 ones to the same
// chain.
type mldsarestart struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	daprd  *daprd.Daprd
	db     *sqlite.SQLite
}

func (m *mldsarestart) Setup(t *testing.T) []framework.Option {
	m.sentry = sentry.New(t, sentry.WithCAKeyAlgorithm("mldsa65"))
	m.db = sqlite.New(t,
		sqlite.WithActorStateStore(true),
		sqlite.WithCreateStateTables(),
	)
	m.place = placement.New(t, placement.WithSentry(t, m.sentry))
	m.sched = scheduler.New(t, scheduler.WithSentry(m.sentry), scheduler.WithID("dapr-scheduler-server-0"))

	m.daprd = daprd.New(t,
		daprd.WithSentry(t, m.sentry),
		daprd.WithPlacementAddresses(m.place.Address()),
		daprd.WithScheduler(m.sched),
		daprd.WithResourceFiles(m.db.GetComponent(t)),
		daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: sign-on
spec:
  features:
  - name: WorkflowHistorySigning
    enabled: true
`),
	)

	return []framework.Option{
		framework.WithProcesses(m.sentry, m.db, m.place, m.sched, m.daprd),
	}
}

func (m *mldsarestart) Run(t *testing.T, ctx context.Context) {
	m.daprd.WaitUntilRunning(t, ctx)

	reg := dworkflow.NewRegistry()
	reg.AddWorkflowN("sign-mldsarestart", func(ctx *dworkflow.WorkflowContext) (any, error) {
		var out string
		if err := ctx.CallActivity("act").Await(&out); err != nil {
			return nil, err
		}
		if err := ctx.WaitForExternalEvent("continue", time.Minute).Await(nil); err != nil {
			return nil, err
		}
		err := ctx.CallActivity("act").Await(&out)
		return out, err
	})
	reg.AddActivityN("act", func(ctx dworkflow.ActivityContext) (any, error) {
		return "out", nil
	})

	client := dworkflow.NewClientWithLogger(m.daprd.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, client.StartWorker(ctx, reg))

	id, err := client.ScheduleWorkflow(ctx, "sign-mldsarestart")
	require.NoError(t, err)

	ec := protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_ECDSA_SHA256_ASN1
	ml := protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_MLDSA65

	// Wait until the first activity result is signed, so the workflow is
	// parked on the external event.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Len(c, fworkflow.ActivityCompletionAttestations(t, ctx, m.db, id), 1)
	}, time.Second*20, time.Millisecond*100)

	m.daprd.ReplaceArg(t, "workload-key-algorithm", "mldsa65")
	m.daprd.Restart(t, ctx)
	m.daprd.WaitUntilRunning(t, ctx)

	client = dworkflow.NewClientWithLogger(m.daprd.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, client.StartWorker(ctx, reg))
	require.NoError(t, client.RaiseEvent(ctx, id, "continue"))

	meta, err := client.WaitForWorkflowCompletion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, dworkflow.StatusCompleted, meta.RuntimeStatus)

	// ECDSA P-384 signatures first, then ML-DSA-65 ones, in one chain.
	algs := fworkflow.SignatureAlgorithms(t, ctx, m.db, id)
	switched := slices.Index(algs, ml)
	require.Positive(t, switched, "expected ECDSA P-384 then ML-DSA-65 signatures, got %v", algs)
	for i, got := range algs {
		want := ec
		if i >= switched {
			want = ml
		}
		assert.Equal(t, want, got, "signature %d", i)
	}
	assert.Equal(t, 2, fworkflow.CertificateCount(t, ctx, m.db, id))

	fworkflow.VerifySignatureChain(t, ctx, m.db, id, m.sentry.CABundle().X509.TrustAnchors)
	fworkflow.VerifyCertAppID(t, ctx, m.db, id, m.daprd.AppID())

	acts := fworkflow.ActivityCompletionAttestations(t, ctx, m.db, id)
	require.Len(t, acts, 2)
	assert.Equal(t, ec, acts[0].GetAlgorithm())
	assert.Equal(t, ml, acts[1].GetAlgorithm())
}
