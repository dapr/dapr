/* Copyright 2025 The Dapr Authors
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
    http://wwb.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package config

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/iowriter/logger"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/workflow"
	"github.com/dapr/dapr/tests/integration/suite"
	dworkflow "github.com/dapr/durabletask-go/workflow"
)

func init() {
	suite.Register(new(completed))
}

type completed struct {
	workflow *workflow.Workflow
}

func (e *completed) Setup(t *testing.T) []framework.Option {
	e.workflow = workflow.New(t,
		workflow.WithDaprdOptions(0, daprd.WithConfigManifests(t, `apiVersion: dapr.io/v1alpha1
kind: Configuration
metadata:
  name: wfpolicy
spec:
  workflow:
    stateRetentionPolicy:
      anyTerminal: "5s"
      completed: "0s"
`)),
	)

	return []framework.Option{
		framework.WithProcesses(e.workflow),
	}
}

func (e *completed) Run(t *testing.T, ctx context.Context) {
	e.workflow.WaitUntilRunning(t, ctx)

	reg := dworkflow.NewRegistry()
	reg.AddWorkflowN("foo1", func(ctx *dworkflow.WorkflowContext) (any, error) {
		require.NoError(t, ctx.CallActivity("bar").Await(nil))
		require.NoError(t, ctx.WaitForExternalEvent("someEvent", time.Minute).Await(nil))
		return nil, nil
	})
	reg.AddWorkflowN("foo2", func(ctx *dworkflow.WorkflowContext) (any, error) {
		require.NoError(t, ctx.CallActivity("bar").Await(nil))
		require.NoError(t, ctx.WaitForExternalEvent("someEvent", time.Minute).Await(nil))
		return nil, errors.New("this is an error")
	})
	reg.AddActivityN("bar", func(ctx dworkflow.ActivityContext) (any, error) {
		return nil, nil
	})
	reg.AddWorkflowN("foo3", func(ctx *dworkflow.WorkflowContext) (any, error) {
		require.NoError(t, ctx.CallActivity("bar").Await(nil))
		return nil, errors.New("this is an error")
	})

	client := dworkflow.NewClientWithLogger(e.workflow.Dapr().GRPCConn(t, ctx), logger.New(t))
	require.NoError(t, client.StartWorker(ctx, reg))

	// Signing mode stores one signature row per history save plus a sigcert row.
	// A terminal instance also stores its retention decision.
	rowsRunning, rowsTerminal, rowsFailed := 8, 12, 9
	if e.workflow.Signing() {
		rowsRunning, rowsTerminal, rowsFailed = 12, 17, 13
	}

	t.Run("completed", func(t *testing.T) {
		id, err := client.ScheduleWorkflow(ctx, "foo1")
		require.NoError(t, err)

		db := e.workflow.DB().GetConnection(t)
		tableName := e.workflow.DB().TableName()

		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			// count is closure-local: EventuallyWithT ticks run in goroutines
			// and a timed-out tick may still be writing when the next starts.
			var count int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tableName).Scan(&count))
			assert.Equal(c, rowsRunning, count)
		}, time.Second*10, time.Millisecond*10)

		require.NoError(t, client.RaiseEvent(ctx, id, "someEvent"))

		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			// count is closure-local: EventuallyWithT ticks run in goroutines
			// and a timed-out tick may still be writing when the next starts.
			var count int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tableName).Scan(&count))
			assert.Equal(c, 0, count)
			assert.Empty(c, e.workflow.Scheduler().ListAllKeys(t, ctx, "dapr/jobs"))
		}, time.Second*5, time.Millisecond*10)
	})

	t.Run("terminated", func(t *testing.T) {
		id, err := client.ScheduleWorkflow(ctx, "foo2")
		require.NoError(t, err)

		db := e.workflow.DB().GetConnection(t)
		tableName := e.workflow.DB().TableName()

		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			// count is closure-local: EventuallyWithT ticks run in goroutines
			// and a timed-out tick may still be writing when the next starts.
			var count int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tableName).Scan(&count))
			assert.Equal(c, rowsRunning, count)
		}, time.Second*10, time.Millisecond*10)

		require.NoError(t, client.TerminateWorkflow(ctx, id))
		time.Sleep(time.Second * 3)

		var count int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tableName).Scan(&count))
		assert.Equal(t, rowsTerminal, count)

		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			// count is closure-local: EventuallyWithT ticks run in goroutines
			// and a timed-out tick may still be writing when the next starts.
			var count int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tableName).Scan(&count))
			assert.Equal(c, 0, count)
			assert.Empty(c, e.workflow.Scheduler().ListAllKeys(t, ctx, "dapr/jobs"))
		}, time.Second*10, time.Millisecond*10)
	})

	t.Run("failed", func(t *testing.T) {
		_, err := client.ScheduleWorkflow(ctx, "foo3")
		require.NoError(t, err)

		db := e.workflow.DB().GetConnection(t)
		tableName := e.workflow.DB().TableName()

		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			// count is closure-local: EventuallyWithT ticks run in goroutines
			// and a timed-out tick may still be writing when the next starts.
			var count int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tableName).Scan(&count))
			assert.Equal(c, rowsFailed, count)
		}, time.Second*10, time.Millisecond*10)

		time.Sleep(time.Second * 3)

		var count int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tableName).Scan(&count))
		assert.Equal(t, rowsFailed, count)

		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			// count is closure-local: EventuallyWithT ticks run in goroutines
			// and a timed-out tick may still be writing when the next starts.
			var count int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tableName).Scan(&count))
			assert.Equal(c, 0, count)
			assert.Empty(c, e.workflow.Scheduler().ListAllKeys(t, ctx, "dapr/jobs"))
		}, time.Second*10, time.Millisecond*10)
	})
}
