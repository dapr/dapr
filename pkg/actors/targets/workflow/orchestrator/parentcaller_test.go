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

package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

func Test_checkParentCaller(t *testing.T) {
	o := &orchestrator{factory: &factory{appID: "victim", namespace: "default"}, actorID: "order-9:0000"}

	tests := map[string]struct {
		caller   string
		callerNS string
		parent   *protos.ParentInstanceInfo
		expCode  codes.Code
	}{
		"other app without a parent is allowed":             {caller: "other", callerNS: "default", expCode: codes.OK},
		"other app naming its own workflow is allowed":      {caller: "other", callerNS: "default", parent: &protos.ParentInstanceInfo{AppID: new("other")}, expCode: codes.OK},
		"other app naming a parent with no app is denied":   {caller: "other", callerNS: "default", parent: &protos.ParentInstanceInfo{}, expCode: codes.PermissionDenied},
		"other app naming this app's workflow is denied":    {caller: "other", callerNS: "default", parent: &protos.ParentInstanceInfo{AppID: new("victim")}, expCode: codes.PermissionDenied},
		"other app naming a third app's workflow is denied": {caller: "other", callerNS: "default", parent: &protos.ParentInstanceInfo{AppID: new("third")}, expCode: codes.PermissionDenied},
		"other app naming itself in another namespace":      {caller: "other", callerNS: "default", parent: &protos.ParentInstanceInfo{AppID: new("other"), AppNamespace: new("ns2")}, expCode: codes.PermissionDenied},
		"this app naming any parent is allowed":             {caller: "victim", callerNS: "default", parent: &protos.ParentInstanceInfo{AppID: new("third")}, expCode: codes.OK},
		"no caller identity is allowed":                     {parent: &protos.ParentInstanceInfo{AppID: new("third")}, expCode: codes.OK},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			create := &backend.CreateWorkflowInstanceRequest{StartEvent: &protos.HistoryEvent{
				EventType: &protos.HistoryEvent_ExecutionStarted{ExecutionStarted: &protos.ExecutionStartedEvent{
					Name:           "Echo",
					ParentInstance: tc.parent,
				}},
			}}

			req := internalsv1pb.NewInternalInvokeRequest("CreateWorkflowInstance")
			workflowacl.SetCallerIdentity(req, tc.caller, tc.callerNS)

			err := o.checkParentCaller(create, req.GetMetadata())
			assert.Equal(t, tc.expCode, status.Code(err), "%v", err)
		})
	}

	assert.NoError(t, o.checkParentCaller(nil, nil))
}

func Test_senderAppID(t *testing.T) {
	o := &orchestrator{factory: &factory{appID: "self"}}

	assert.Empty(t, o.senderAppID("", ""))
	assert.Equal(t, "named", o.senderAppID("", "named"))
	assert.Equal(t, "named", o.senderAppID("self", "named"))
	assert.Equal(t, "other", o.senderAppID("other", "named"))

	md := internalsv1pb.NewInternalInvokeRequest("RecursivePurgeWorkflowState").
		WithMetadata(map[string][]string{todo.MetadataSenderAppID: {"named"}}).
		GetMetadata()
	assert.Equal(t, "named", namedAppID(md))
	assert.Empty(t, namedAppID(nil))
}
