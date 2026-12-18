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
	"google.golang.org/grpc"

	"github.com/dapr/durabletask-go/api/protos"
)

// registerDispatchTokens wraps the durabletask executor's registration so that
// the completion token of each activity work item is recorded, by record, as
// the work item goes to a worker. The engine mints the token for each
// dispatch and tells the backend nothing of it otherwise; the backend tells
// by it whether a refused report of a key is the dispatch's own.
func registerDispatchTokens(register func(grpc.ServiceRegistrar), record func(instanceID string, taskID int32, token string)) func(grpc.ServiceRegistrar) {
	return func(s grpc.ServiceRegistrar) {
		register(dispatchTokensRegistrar{ServiceRegistrar: s, record: record})
	}
}

type dispatchTokensRegistrar struct {
	grpc.ServiceRegistrar
	record func(instanceID string, taskID int32, token string)
}

func (r dispatchTokensRegistrar) RegisterService(desc *grpc.ServiceDesc, impl any) {
	if srv, ok := impl.(protos.TaskHubSidecarServiceServer); ok {
		impl = dispatchTokensServer{TaskHubSidecarServiceServer: srv, record: r.record}
	}
	r.ServiceRegistrar.RegisterService(desc, impl)
}

type dispatchTokensServer struct {
	protos.TaskHubSidecarServiceServer
	record func(instanceID string, taskID int32, token string)
}

func (s dispatchTokensServer) GetWorkItems(req *protos.GetWorkItemsRequest, stream protos.TaskHubSidecarService_GetWorkItemsServer) error {
	return s.TaskHubSidecarServiceServer.GetWorkItems(req, dispatchTokensStream{TaskHubSidecarService_GetWorkItemsServer: stream, record: s.record})
}

type dispatchTokensStream struct {
	protos.TaskHubSidecarService_GetWorkItemsServer
	record func(instanceID string, taskID int32, token string)
}

// Send records the token before the work item goes, so that it is known
// before the worker can report.
func (s dispatchTokensStream) Send(wi *protos.WorkItem) error {
	if ar := wi.GetActivityRequest(); ar != nil && wi.GetCompletionToken() != "" {
		s.record(ar.GetWorkflowInstance().GetInstanceId(), ar.GetTaskId(), wi.GetCompletionToken())
	}
	return s.TaskHubSidecarService_GetWorkItemsServer.Send(wi)
}
