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
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	wfaclapi "github.com/dapr/dapr/pkg/apis/workflowaccesspolicy/v1alpha1"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api/protos"
)

// checkResultDestination binds the workflow the result of this Execute will
// be delivered to (Router.SourceAppID, with the instance encoded in the actor
// ID) to the authenticated caller. A dispatching orchestrator always stamps
// its own app ID as the source, so a caller from another app may only have
// the result delivered back to itself: otherwise an app allowed a single
// activity here could resolve a pending task of this app's own workflows, or
// of any workflow that dispatched a task to this app, under this app's
// identity and without the workflow owner's policy ever seeing the caller.
// Same-app calls and calls without a caller identity (no mTLS) are not bound.
func (a *activity) checkResultDestination(invocation *protos.ActivityInvocation, md map[string]*internalsv1pb.ListStringValue) error {
	callerAppID := workflowacl.CallerAppID(md)
	if callerAppID == "" || callerAppID == a.appID {
		return nil
	}

	sourceAppID := invocation.GetHistoryEvent().GetRouter().GetSourceAppID()
	if sourceAppID == callerAppID {
		return nil
	}

	log.Warnf("Activity actor '%s': denied Execute from app '%s' whose result would be delivered to app '%s'", a.actorID, callerAppID, sourceAppID)
	diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeActivity), string(wfaclapi.WorkflowOperationSchedule))
	return status.Errorf(codes.PermissionDenied, "activity result destination app '%s' does not match caller app '%s'", sourceAppID, callerAppID)
}

// checkBuiltinCaller refuses another app executing an activity daprd
// implements. Those are the steps of the built-in workflows, which run on this
// app: called directly, a step runs without the checks its workflow makes
// before it (the hooks of an MCPServer, for one).
func (a *activity) checkBuiltinCaller(activityName string, md map[string]*internalsv1pb.ListStringValue) error {
	callerAppID := workflowacl.CallerAppID(md)
	if callerAppID == "" || callerAppID == a.appID || !strings.HasPrefix(activityName, common.ReservedNamePrefix) {
		return nil
	}

	log.Warnf("Activity actor '%s': denied Execute of built-in activity '%s' from app '%s'", a.actorID, activityName, callerAppID)
	diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeActivity), string(wfaclapi.WorkflowOperationSchedule))
	return status.Errorf(codes.PermissionDenied, "app '%s' cannot execute the built-in activity '%s'", callerAppID, activityName)
}

func (a *activity) checkAccessPolicy(method string, data []byte, md map[string]*internalsv1pb.ListStringValue) error {
	if a.workflowAccessPolicies == nil {
		return nil
	}
	policies := a.workflowAccessPolicies.Load()
	if policies == nil {
		return nil
	}

	callerAppID := workflowacl.CallerAppID(md)
	if policies.SelfCallExempt(a.appID, callerAppID, &a.selfCallerWarned) {
		return nil
	}

	name, history, err := workflowacl.ActivityNameFromExecute(method, data)
	if err != nil {
		log.Warnf("Activity actor '%s': workflow access policy denied call '%s': could not extract name from request: %v", a.actorID, method, err)
		diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeActivity), method)
		return status.Errorf(codes.PermissionDenied, "%s: malformed request for method '%s'", workflowacl.DeniedMessageBase, method)
	}
	if name == "" {
		// Non-Execute methods on the activity actor are only valid from the
		// local daprd. Cross-app callers cannot invoke them.
		log.Warnf("Activity actor '%s': workflow access policy denied cross-app call to non-Execute method '%s' from app '%s'", a.actorID, method, callerAppID)
		diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeActivity), method)
		return status.Errorf(codes.PermissionDenied, "%s: app '%s' cannot invoke method '%s'", workflowacl.DeniedMessageBase, callerAppID, method)
	}

	if callerAppID == "" {
		log.Warnf("Activity actor '%s': workflow access policy denied call '%s' with missing caller identity", a.actorID, method)
		diag.DefaultMonitoring.WorkflowACLActionDenied("", string(workflowacl.OperationTypeActivity), string(wfaclapi.WorkflowOperationSchedule))
		return status.Errorf(codes.PermissionDenied, "%s: caller identity missing on activity '%s' schedule", workflowacl.DeniedMessageBase, name)
	}

	allowed, reason := policies.Evaluate(callerAppID, workflowacl.OperationTypeActivity, wfaclapi.WorkflowOperationSchedule, name, history, a.signing.Enabled())
	if !allowed {
		log.Warnf("Activity actor '%s': workflow access policy denied app '%s' on activity '%s' (reason=%s)", a.actorID, callerAppID, name, reason)
		diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeActivity), string(wfaclapi.WorkflowOperationSchedule))
		return status.Errorf(codes.PermissionDenied, "%s: app '%s' schedule on activity '%s'", workflowacl.DeniedMessageBase, callerAppID, name)
	}

	diag.DefaultMonitoring.WorkflowACLActionAllowed(callerAppID, string(workflowacl.OperationTypeActivity), string(wfaclapi.WorkflowOperationSchedule))
	return nil
}
