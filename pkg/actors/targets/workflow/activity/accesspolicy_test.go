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

package activity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api/protos"
)

func Test_checkResultDestination(t *testing.T) {
	a := &activity{factory: &factory{appID: "testapp"}, actorID: "wf::3::0"}

	tests := map[string]struct {
		caller  string
		source  *string
		expCode codes.Code
	}{
		"other app naming itself is allowed":       {caller: "other", source: new("other"), expCode: codes.OK},
		"other app naming this app is denied":      {caller: "other", source: new("testapp"), expCode: codes.PermissionDenied},
		"other app naming a third app is denied":   {caller: "other", source: new("victim"), expCode: codes.PermissionDenied},
		"other app without a router is denied":     {caller: "other", source: nil, expCode: codes.PermissionDenied},
		"this app naming another app is allowed":   {caller: "testapp", source: new("victim"), expCode: codes.OK},
		"no caller identity naming another app ok": {caller: "", source: new("victim"), expCode: codes.OK},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			invocation := &protos.ActivityInvocation{HistoryEvent: new(protos.HistoryEvent)}
			if tc.source != nil {
				invocation.HistoryEvent.Router = &protos.TaskRouter{SourceAppID: *tc.source}
			}

			req := internalsv1pb.NewInternalInvokeRequest("Execute")
			if tc.caller != "" {
				workflowacl.SetCallerIdentity(req, tc.caller, "default")
			}

			err := a.checkResultDestination(invocation, req.GetMetadata())
			assert.Equal(t, tc.expCode, status.Code(err), "%v", err)
		})
	}
}
