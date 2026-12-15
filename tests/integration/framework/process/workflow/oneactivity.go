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
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/dapr/durabletask-go/api/protos"
)

// ServeOneActivity answers the workflow turns the worker receives for a
// workflow that schedules one activity and completes once its result is in
// its history. It sends the activity work items on the returned channel and
// leaves them for the test to answer. Turns are answered on their own
// goroutine, so that a result publish waiting for a turn never waits for
// the test.
func (r *RawWorker) ServeOneActivity(ctx context.Context) <-chan *protos.WorkItem {
	activities := make(chan *protos.WorkItem, 1)
	go func() {
		for wi := range r.items {
			if wi.GetActivityRequest() != nil {
				select {
				case activities <- wi:
				case <-ctx.Done():
					return
				}
				continue
			}
			wr := wi.GetWorkflowRequest()
			resp := &protos.WorkflowResponse{InstanceId: wr.GetInstanceId(), CompletionToken: wi.GetCompletionToken()}
			var scheduled, completed bool
			for _, e := range append(wr.GetPastEvents(), wr.GetNewEvents()...) {
				scheduled = scheduled || e.GetTaskScheduled() != nil
				completed = completed || e.GetTaskCompleted() != nil
			}
			switch {
			case !scheduled:
				resp.Actions = append(resp.Actions, &protos.WorkflowAction{
					WorkflowActionType: &protos.WorkflowAction_ScheduleTask{ScheduleTask: &protos.ScheduleTaskAction{Name: "act"}},
				})
			case completed:
				resp = CompletedResponse(wi)
			}
			//nolint:errcheck
			r.client.CompleteWorkflowTask(ctx, resp)
		}
	}()
	return activities
}

// NextActivity returns the next activity work item from activities.
func NextActivity(t *testing.T, ctx context.Context, activities <-chan *protos.WorkItem) *protos.WorkItem {
	t.Helper()
	select {
	case wi := <-activities:
		return wi
	case <-ctx.Done():
		require.FailNow(t, "no activity work item")
		return nil
	}
}

// ActivityResult is a successful result for the activity work item wi,
// echoing its completion token.
func ActivityResult(wi *protos.WorkItem) *protos.ActivityResponse {
	ar := wi.GetActivityRequest()
	return &protos.ActivityResponse{
		InstanceId:      ar.GetWorkflowInstance().GetInstanceId(),
		TaskId:          ar.GetTaskId(),
		Result:          wrapperspb.String(`"ok"`),
		CompletionToken: wi.GetCompletionToken(),
	}
}
