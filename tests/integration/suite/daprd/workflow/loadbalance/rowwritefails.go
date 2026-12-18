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

package loadbalance

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/exec"
	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(rowwritefails))
}

// rowwritefails is completionmove with the first report row writes on daprd 1
// failing, as a failed state store write does. The reporting daprd tries the
// forward again, the row is written, and every workflow completes with no
// activity run twice.
type rowwritefails struct {
	workflow *workflow.Workflow
	logline  *logline.LogLine
}

func (r *rowwritefails) Setup(t *testing.T) []framework.Option {
	appID := uuid.NewString()
	env := exec.WithEnvVars(t, "DAPR_WORKFLOW_TEST_FAIL_REPORT_ROWS", "3")
	r.logline = logline.New(t, logline.WithCaptureAll())
	r.workflow = workflow.New(t,
		workflow.WithDaprds(2),
		workflow.WithClusteredDeployment(true),
		workflow.WithDaprdOptions(0, daprd.WithAppID(appID), daprd.WithExecOptions(env)),
		workflow.WithDaprdOptions(1, daprd.WithAppID(appID),
			daprd.WithExecOptions(env, exec.WithStdout(r.logline.Stdout()), exec.WithStderr(r.logline.Stderr())),
		),
	)
	return []framework.Option{framework.WithProcesses(r.logline, r.workflow)}
}

func (r *rowwritefails) Run(t *testing.T, ctx context.Context) {
	r.workflow.WaitUntilRunning(t, ctx)

	const instances = 12
	route := &workflow.RouteComplete{Other: r.workflow.DaprN(1).GRPCConn(t, ctx)}
	m := r.workflow.StartMovedActivities(t, ctx, route, instances)

	r.workflow.MoveKeys(t, ctx, 1)
	m.Release()

	m.WaitAllCompleted(t, ctx, 15*time.Second)
	assert.Equal(t, int32(instances), m.Ran(), "no activity may run again")
	r.workflow.AssertReportRows(t, ctx, 1)
	assert.Equal(t, 3, r.logline.Count("TEST INJECTION: failing the report row write"))
}
