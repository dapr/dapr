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

package workflow

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/report"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
)

// reportRowKey is the state key of the report row of task 0 of instance id,
// under the activity actor type of daprd 0.
func (w *Workflow) reportRowKey(id api.InstanceID) string {
	return w.daprds[0].AppID() + "||" + w.ActivityActorType(0) + "||" + common.ActivityActorID(string(id), 0) + "||report"
}

// WriteReportRow writes row as the report row of task 0 of instance id.
func (w *Workflow) WriteReportRow(t *testing.T, ctx context.Context, id api.InstanceID, row report.Row) {
	t.Helper()
	b, err := report.Encode(row)
	require.NoError(t, err)
	w.db.WriteStateValue(t, ctx, w.reportRowKey(id), b)
}

// ReadReportRow returns the report row of task 0 of instance id, or nil if
// there is none.
func (w *Workflow) ReadReportRow(t *testing.T, ctx context.Context, id api.InstanceID) *report.Row {
	t.Helper()
	var value string
	var binary bool
	err := w.db.GetConnection(t).QueryRowContext(ctx,
		"SELECT value, is_binary FROM "+w.db.TableName()+" WHERE key = ?", w.reportRowKey(id),
	).Scan(&value, &binary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	require.NoError(t, err)
	raw := []byte(value)
	if binary {
		raw, err = base64.StdEncoding.DecodeString(value)
		require.NoError(t, err)
	}
	row, err := report.Decode(raw)
	require.NoError(t, err)
	return &row
}

// ReportRowExpires reports whether the report row of task 0 of instance id
// has an expiry time, and whether there is such a row.
func (w *Workflow) ReportRowExpires(t *testing.T, ctx context.Context, id api.InstanceID) (expires, found bool) {
	t.Helper()
	err := w.db.GetConnection(t).QueryRowContext(ctx,
		"SELECT expiration_time IS NOT NULL FROM "+w.db.TableName()+" WHERE key = ?", w.reportRowKey(id),
	).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false
	}
	require.NoError(t, err)
	return expires, true
}

// OtherDispatchReport is a report for task 0 of instance id from another
// dispatch: its completion token, "another-dispatch", is no dispatch's here.
func OtherDispatchReport(t *testing.T, id api.InstanceID) []byte {
	t.Helper()
	b, err := proto.Marshal(&protos.ActivityResponse{
		InstanceId:      string(id),
		TaskId:          0,
		Result:          wrapperspb.String(`"another dispatch"`),
		CompletionToken: "another-dispatch",
	})
	require.NoError(t, err)
	return b
}
