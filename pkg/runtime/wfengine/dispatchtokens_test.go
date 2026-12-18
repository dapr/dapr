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

package wfengine

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/dapr/durabletask-go/api/protos"
)

type sentWorkItems struct {
	grpc.ServerStream
	sent []*protos.WorkItem
}

func (s *sentWorkItems) Send(wi *protos.WorkItem) error {
	s.sent = append(s.sent, wi)
	return nil
}

// The completion token of each activity work item is recorded before it goes
// to the worker; other work items go as they are.
func TestDispatchTokensStream(t *testing.T) {
	type dispatch struct {
		instanceID string
		taskID     int32
		token      string
	}
	var recorded []dispatch
	inner := new(sentWorkItems)
	stream := dispatchTokensStream{
		TaskHubSidecarService_GetWorkItemsServer: inner,
		record: func(instanceID string, taskID int32, token string) {
			assert.Empty(t, inner.sent, "recorded before it goes")
			recorded = append(recorded, dispatch{instanceID, taskID, token})
		},
	}

	activity := &protos.WorkItem{
		Request: &protos.WorkItem_ActivityRequest{ActivityRequest: &protos.ActivityRequest{
			WorkflowInstance: &protos.WorkflowInstance{InstanceId: "wf"},
			TaskId:           3,
		}},
		CompletionToken: "tok",
	}
	require.NoError(t, stream.Send(activity))
	require.NoError(t, stream.Send(&protos.WorkItem{
		Request:         &protos.WorkItem_WorkflowRequest{WorkflowRequest: &protos.WorkflowRequest{InstanceId: "wf"}},
		CompletionToken: "wftok",
	}))

	assert.Equal(t, []dispatch{{"wf", 3, "tok"}}, recorded)
	assert.Len(t, inner.sent, 2)
}
