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

// mldsa runs signed workflows on daprds with ML-DSA-65 and ML-DSA-87 workload
// keys under an ML-DSA-65 Sentry CA. Every stored history signature and
// attestation must carry the ML-DSA algorithm of the daprd that made it.
type mldsa struct {
	sentry *sentry.Sentry
	db     *sqlite.SQLite
	daprds map[protos.SignatureAlgorithm]*daprd.Daprd
}

func (m *mldsa) Setup(t *testing.T) []framework.Option {
	m.sentry = sentry.New(t, sentry.WithCAKeyAlgorithm("mldsa65"))
	m.db = sqlite.New(t,
		sqlite.WithActorStateStore(true),
		sqlite.WithCreateStateTables(),
	)
	place := placement.New(t, placement.WithSentry(t, m.sentry))
	sched := scheduler.New(t, scheduler.WithSentry(m.sentry), scheduler.WithID("dapr-scheduler-server-0"))

	newDaprd := func(keyAlg string) *daprd.Daprd {
		return daprd.New(t,
			daprd.WithAppID("sign-"+keyAlg),
			daprd.WithWorkloadKeyAlgorithm(keyAlg),
			daprd.WithSentry(t, m.sentry),
			daprd.WithPlacementAddresses(place.Address()),
			daprd.WithScheduler(sched),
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
	}
	d65, d87 := newDaprd("mldsa65"), newDaprd("mldsa87")
	m.daprds = map[protos.SignatureAlgorithm]*daprd.Daprd{
		protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_MLDSA65: d65,
		protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_MLDSA87: d87,
	}

	return []framework.Option{
		framework.WithProcesses(m.sentry, m.db, place, sched, d65, d87),
	}
}

func (m *mldsa) Run(t *testing.T, ctx context.Context) {
	for alg, d := range m.daprds {
		t.Run(alg.String(), func(t *testing.T) {
			d.WaitUntilRunning(t, ctx)

			reg := dworkflow.NewRegistry()
			reg.AddWorkflowN("sign-mldsa", func(ctx *dworkflow.WorkflowContext) (any, error) {
				var out string
				if err := ctx.CallActivity("act", dworkflow.WithActivityInput("in")).Await(&out); err != nil {
					return nil, err
				}
				return out, ctx.CallChildWorkflow("child", dworkflow.WithChildWorkflowInput(out)).Await(&out)
			})
			reg.AddWorkflowN("child", func(ctx *dworkflow.WorkflowContext) (any, error) {
				var in string
				err := ctx.GetInput(&in)
				return in, err
			})
			reg.AddActivityN("act", func(ctx dworkflow.ActivityContext) (any, error) {
				return "out", nil
			})

			client := dworkflow.NewClientWithLogger(d.GRPCConn(t, ctx), logger.New(t))
			require.NoError(t, client.StartWorker(ctx, reg))

			id, err := client.ScheduleWorkflow(ctx, "sign-mldsa")
			require.NoError(t, err)
			_, err = client.WaitForWorkflowCompletion(ctx, id)
			require.NoError(t, err)

			trust := m.sentry.CABundle().X509.TrustAnchors
			fworkflow.VerifySignatureChain(t, ctx, m.db, id, trust)
			fworkflow.VerifyCertAppID(t, ctx, m.db, id, d.AppID())

			algs := fworkflow.SignatureAlgorithms(t, ctx, m.db, id)
			require.GreaterOrEqual(t, len(algs), 2)
			for i, got := range algs {
				assert.Equal(t, alg, got, "signature %d", i)
			}

			acts := fworkflow.ActivityCompletionAttestations(t, ctx, m.db, id)
			require.Len(t, acts, 1)
			assert.Equal(t, alg, acts[0].GetAlgorithm())
			childs := fworkflow.ChildCompletionAttestations(t, ctx, m.db, id)
			require.Len(t, childs, 1)
			assert.Equal(t, alg, childs[0].GetAlgorithm())

			childID := fworkflow.ChildInstanceIDFromHistory(t, ctx, m.db, id)
			require.NotEmpty(t, childID)
			fworkflow.VerifySignatureChain(t, ctx, m.db, childID, trust)
			for i, got := range fworkflow.SignatureAlgorithms(t, ctx, m.db, childID) {
				assert.Equal(t, alg, got, "child signature %d", i)
			}
		})
	}
}
