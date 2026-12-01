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
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/healthz"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	"github.com/dapr/dapr/pkg/modes"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/dapr/pkg/security"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/framework/process/sqlite"
	fworkflow "github.com/dapr/dapr/tests/integration/framework/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend/historysigning"
	"github.com/dapr/durabletask-go/client"
	"github.com/dapr/durabletask-go/task"
)

func init() {
	suite.Register(new(forgedattestation))
}

// forgedattestation verifies that an activity result attested by another app
// with its own Sentry identity is not accepted for a task the workflow
// dispatched to its own app: the forged result is dropped and the result of
// the real activity, attested by the workflow's app, completes the workflow.
type forgedattestation struct {
	sentry *sentry.Sentry
	place  *placement.Placement
	sched  *scheduler.Scheduler
	db     *sqlite.SQLite
	daprd  *daprd.Daprd
}

func (f *forgedattestation) Setup(t *testing.T) []framework.Option {
	f.sentry = sentry.New(t)
	f.db = sqlite.New(t,
		sqlite.WithActorStateStore(true),
		sqlite.WithCreateStateTables(),
	)
	f.place = placement.New(t, placement.WithSentry(t, f.sentry))
	f.sched = scheduler.New(t, scheduler.WithSentry(f.sentry), scheduler.WithID("dapr-scheduler-server-0"))

	f.daprd = daprd.New(t,
		daprd.WithSentry(t, f.sentry),
		daprd.WithPlacementAddresses(f.place.Address()),
		daprd.WithScheduler(f.sched),
		daprd.WithResourceFiles(f.db.GetComponent(t)),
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
		framework.WithProcesses(f.sentry, f.db, f.place, f.sched, f.daprd),
	}
}

func (f *forgedattestation) Run(t *testing.T, ctx context.Context) {
	f.daprd.WaitUntilRunning(t, ctx)

	// The real activity does not report until the forged result has been
	// delivered.
	release := make(chan struct{})
	reg := task.NewTaskRegistry()
	require.NoError(t, reg.AddWorkflowN("ApproveOrder", func(ctx *task.WorkflowContext) (any, error) {
		var verdict string
		err := ctx.CallActivity("Review", task.WithActivityInput("order-1")).Await(&verdict)
		return verdict, err
	}))
	require.NoError(t, reg.AddActivityN("Review", func(ctx task.ActivityContext) (any, error) {
		select {
		case <-release:
		case <-ctx.Context().Done():
		}
		return "REJECTED", nil
	}))

	cl := client.NewTaskHubGrpcClient(f.daprd.GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, cl.StartWorkItemListener(ctx, reg))

	id, err := cl.ScheduleNewWorkflow(ctx, "ApproveOrder")
	require.NoError(t, err)
	// A turn dispatches its work before it saves, so wait for the scheduling
	// to be in the persisted history.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		hist, herr := cl.GetInstanceHistory(ctx, id)
		if assert.NoError(c, herr) {
			assert.True(c, slices.ContainsFunc(hist.GetEvents(), fworkflow.IsTaskScheduledFor(0)))
		}
	}, 20*time.Second, 10*time.Millisecond)

	// The attacker is another app, with an identity issued by the same Sentry.
	namespace := f.daprd.Namespace()
	sctx, cancel := context.WithCancel(ctx)
	sec, err := security.New(sctx, security.Options{
		SentryAddress:            f.sentry.Address(),
		ControlPlaneTrustDomain:  f.sentry.TrustDomain(t),
		ControlPlaneNamespace:    f.sentry.Namespace(),
		TrustAnchors:             f.sentry.CABundle().X509.TrustAnchors,
		AppID:                    "attacker",
		Mode:                     modes.StandaloneMode,
		MTLSEnabled:              true,
		Healthz:                  healthz.New(),
		OverrideRequestNamespace: &namespace,
	})
	require.NoError(t, err)
	errCh := make(chan error, 1)
	go func() { errCh <- sec.Run(sctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-errCh)
	})
	attacker, err := sec.Handler(sctx)
	require.NoError(t, err)

	// A well-formed attestation for the pending task, signed with the
	// attacker's own key and carrying the attacker's certificate chain.
	attestation, certChain, err := historysigning.BuildActivityAttestation(attacker.Signer(), historysigning.ActivityAttestationInput{
		ParentInstanceId:      string(id),
		ParentTaskScheduledId: 0,
		ActivityName:          "Review",
		Input:                 wrapperspb.String(`"order-1"`),
		Output:                wrapperspb.String(`"ATTACKER_APPROVED"`),
		TerminalStatus:        protos.ActivityTerminalStatus_ACTIVITY_TERMINAL_STATUS_COMPLETED,
	})
	require.NoError(t, err)
	data, err := proto.Marshal(&protos.HistoryEvent{
		EventId:   -1,
		Timestamp: timestamppb.Now(),
		EventType: &protos.HistoryEvent_TaskCompleted{
			TaskCompleted: &protos.TaskCompletedEvent{
				TaskScheduledId:   0,
				Result:            wrapperspb.String(`"ATTACKER_APPROVED"`),
				Attestation:       attestation,
				SignerCertificate: certChain,
			},
		},
	})
	require.NoError(t, err)

	conn, err := grpc.NewClient(f.daprd.InternalGRPCAddress(),
		attacker.GRPCDialOptionMTLSUnknownTrustDomain(namespace, f.daprd.AppID()))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })

	// Whether the call itself is refused is not what is under test: the
	// forged result must not become the result of the task.
	_, err = internalsv1pb.NewServiceInvocationClient(conn).CallActor(ctx,
		internalsv1pb.NewInternalInvokeRequest(todo.AddWorkflowEventMethod).
			WithActor("dapr.internal."+namespace+"."+f.daprd.AppID()+".workflow", string(id)).
			WithData(data).
			WithContentType(invokev1.ProtobufContentType))
	t.Logf("delivering the forged completion returned: %v", err)

	close(release)

	meta, err := cl.WaitForWorkflowCompletion(ctx, id, api.WithFetchPayloads(true))
	require.NoError(t, err)
	assert.Equal(t, protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED, meta.GetRuntimeStatus())
	assert.Equal(t, `"REJECTED"`, meta.GetOutput().GetValue())
}
