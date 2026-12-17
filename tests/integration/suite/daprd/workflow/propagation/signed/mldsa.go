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

package signed

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	procworkflow "github.com/dapr/dapr/tests/integration/framework/process/workflow"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(mldsa))
}

// mldsa is lineage A->B->C where the three apps use different workload key
// algorithms under an ML-DSA-65 Sentry CA: App0 ML-DSA-65, App1 the default
// ECDSA P-384, App2 ML-DSA-87. App1 verifies an ML-DSA chunk, App2 verifies a
// lineage holding an ML-DSA-65 chunk and an ECDSA P-384 chunk.
type mldsa struct {
	sentry   *sentry.Sentry
	workflow *procworkflow.Workflow

	leafApps atomic.Int64
}

func (m *mldsa) Setup(t *testing.T) []framework.Option {
	m.sentry = sentry.New(t, sentry.WithCAKeyAlgorithm("mldsa65"))
	m.workflow = procworkflow.New(t,
		procworkflow.WithDaprds(3),
		procworkflow.WithSentryInstance(m.sentry),
		procworkflow.WithHistorySigning(t),
		procworkflow.WithDaprdOptions(0, daprd.WithWorkloadKeyAlgorithm("mldsa65")),
		procworkflow.WithDaprdOptions(2, daprd.WithWorkloadKeyAlgorithm("mldsa87")),
	)
	return []framework.Option{framework.WithProcesses(m.sentry, m.workflow)}
}

func (m *mldsa) Run(t *testing.T, ctx context.Context) {
	m.workflow.WaitUntilRunning(t, ctx)

	m.workflow.Registry().AddWorkflowN("mldsaRoot", func(ctx *task.WorkflowContext) (any, error) {
		var r string
		return r, ctx.CallChildWorkflow("mldsaMiddle",
			task.WithChildWorkflowAppID(m.workflow.DaprN(1).AppID()),
			task.WithHistoryPropagation(api.PropagateLineage()),
		).Await(&r)
	})
	m.workflow.RegistryN(1).AddWorkflowN("mldsaMiddle", func(ctx *task.WorkflowContext) (any, error) {
		var r string
		return r, ctx.CallChildWorkflow("mldsaLeaf",
			task.WithChildWorkflowAppID(m.workflow.DaprN(2).AppID()),
			task.WithHistoryPropagation(api.PropagateLineage()),
		).Await(&r)
	})
	m.workflow.RegistryN(2).AddWorkflowN("mldsaLeaf", func(ctx *task.WorkflowContext) (any, error) {
		if ph := ctx.GetPropagatedHistory(); ph != nil {
			m.leafApps.Store(int64(len(ph.GetAppIDs())))
		}
		return statusDone, nil
	})

	client0 := m.workflow.BackendClient(t, ctx)
	m.workflow.BackendClientN(t, ctx, 1)
	m.workflow.BackendClientN(t, ctx, 2)

	id, err := client0.ScheduleNewWorkflow(ctx, "mldsaRoot")
	require.NoError(t, err)
	meta, err := client0.WaitForWorkflowCompletion(ctx, id, api.WithFetchPayloads(true))
	require.NoError(t, err)
	require.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus(),
		"root workflow must complete; mixed-algorithm propagation must verify at every hop")
	assert.Equal(t, int64(2), m.leafApps.Load(), "leaf must observe history from both upstream apps")

	db := m.workflow.DB()
	middleID := fworkflow.ChildInstanceIDFromHistory(t, ctx, db, string(id))
	require.NotEmpty(t, middleID)
	leafID := fworkflow.ChildInstanceIDFromHistory(t, ctx, db, middleID)
	require.NotEmpty(t, leafID)

	want := map[string]protos.SignatureAlgorithm{
		m.workflow.Dapr().AppID():   protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_MLDSA65,
		m.workflow.DaprN(1).AppID(): protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_ECDSA_SHA256_ASN1,
	}
	_, ph := fworkflow.ReadPropagatedHistory(t, ctx, db, leafID)
	require.Len(t, ph.GetChunks(), 2)
	for _, chunk := range ph.GetChunks() {
		require.NotEmpty(t, chunk.GetRawSignatures())
		for i, raw := range chunk.GetRawSignatures() {
			var sig protos.HistorySignature
			require.NoError(t, proto.Unmarshal(raw, &sig))
			assert.Equal(t, want[chunk.GetAppId()], sig.GetAlgorithm(), "chunk %s signature %d", chunk.GetAppId(), i)
		}
	}

	trust := m.sentry.CABundle().X509.TrustAnchors
	for instanceID, alg := range map[string]protos.SignatureAlgorithm{
		string(id): protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_MLDSA65,
		middleID:   protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_ECDSA_SHA256_ASN1,
		leafID:     protos.SignatureAlgorithm_SIGNATURE_ALGORITHM_MLDSA87,
	} {
		fworkflow.VerifySignatureChain(t, ctx, db, instanceID, trust)
		for i, got := range fworkflow.SignatureAlgorithms(t, ctx, db, instanceID) {
			assert.Equal(t, alg, got, "%s signature %d", instanceID, i)
		}
	}
}
