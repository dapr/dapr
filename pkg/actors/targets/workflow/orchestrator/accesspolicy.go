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
	"cmp"
	"context"
	"errors"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/orchestrator/messages"
	wfaclapi "github.com/dapr/dapr/pkg/apis/workflowaccesspolicy/v1alpha1"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	schedule "github.com/dapr/dapr/pkg/runtime/wfengine/inprocess/schedule/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

// isLocalSyntheticFailure reports whether e is a failure event this app authored
// itself — a WorkflowAccessPolicy denial or an occupied-instance-ID rejection —
// rather than a completion received over the wire. Such events carry no
// attestation by design, so they must not be checked against one. A remote
// completion carries the sender's appID and is unaffected.
func (o *orchestrator) isLocalSyntheticFailure(e *backend.HistoryEvent) bool {
	if e.GetRouter().GetSourceAppID() != o.appID {
		return false
	}
	fd := e.GetChildWorkflowInstanceFailed().GetFailureDetails()
	if fd == nil {
		fd = e.GetTaskFailed().GetFailureDetails()
	}
	et := fd.GetErrorType()
	return et == messages.ErrorTypeAccessPolicyDenied || et == messages.ErrorTypeAlreadyExists
}

// checkParentCaller refuses a create from another app whose start event
// names a parent workflow that is not the caller's. The created instance
// delivers its completion to that parent, and a parent on this app receives
// it as a self-call, so a caller could otherwise pass its output off as the
// result of a child workflow. A real child creation always stamps the
// creating app and namespace as the parent's. Applies with or without a
// policy; same-app callers and calls without a caller identity are exempt.
func (o *orchestrator) checkParentCaller(create *backend.CreateWorkflowInstanceRequest, md map[string]*internalsv1pb.ListStringValue) error {
	callerAppID := workflowacl.CallerAppID(md)
	parent := create.GetStartEvent().GetExecutionStarted().GetParentInstance()
	if callerAppID == "" || callerAppID == o.appID || parent == nil {
		return nil
	}

	parentAppID := cmp.Or(parent.GetAppID(), o.appID)
	parentNamespace := cmp.Or(parent.GetAppNamespace(), o.namespace)
	callerNamespace := cmp.Or(workflowacl.CallerNamespace(md), o.namespace)
	if parentAppID == callerAppID && parentNamespace == callerNamespace {
		return nil
	}

	log.Warnf("Workflow actor '%s': denied create from app '%s' naming a parent workflow on app '%s'", o.actorID, callerAppID, parentAppID)
	diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeWorkflow), string(wfaclapi.WorkflowOperationSchedule))
	return status.Errorf(codes.PermissionDenied, "app '%s' cannot create workflow '%s' as a child of a workflow on app '%s'", callerAppID, o.actorID, parentAppID)
}

// checkScheduleCaller refuses another app creating the workflow schedule
// workflow, or any workflow under a schedule's instance ID. The schedule
// workflow starts whatever workflow its input names under this app's
// identity, and its input is only validated by the workflow schedule API,
// which always creates it from this app.
func (o *orchestrator) checkScheduleCaller(create *backend.CreateWorkflowInstanceRequest, md map[string]*internalsv1pb.ListStringValue) error {
	callerAppID := workflowacl.CallerAppID(md)
	if create == nil || callerAppID == "" || callerAppID == o.appID {
		return nil
	}

	es := create.GetStartEvent().GetExecutionStarted()
	if es.GetName() != schedule.WorkflowName && !strings.HasPrefix(o.actorID, schedule.InstanceIDPrefix) {
		return nil
	}

	log.Warnf("Workflow actor '%s': denied create of a workflow schedule from app '%s'", o.actorID, callerAppID)
	diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeWorkflow), string(wfaclapi.WorkflowOperationSchedule))
	return status.Errorf(codes.PermissionDenied, "app '%s' cannot create a workflow schedule on app '%s'", callerAppID, o.appID)
}

// preLoadedMeta lets callers that have already loaded the actor's metadata
// (e.g. handleStream which needs ometa for the response anyway) skip the
// state load inside the access check. Pass nil to load on demand.
func (o *orchestrator) checkAccessPolicy(ctx context.Context, method string, data []byte, parsedAddEvent *backend.HistoryEvent, preLoadedMeta *backend.WorkflowMetadata, md map[string]*internalsv1pb.ListStringValue) error {
	var policies *workflowacl.CompiledPolicies
	if o.workflowAccessPolicies != nil {
		policies = o.workflowAccessPolicies.Load()
	}

	// No policy allows every operation to every caller. It does not open the
	// internal protocol: completions and non-subject methods from another
	// app are refused below exactly as with a policy loaded. Without mTLS
	// there is no caller identity to refuse.
	callerAppID := workflowacl.CallerAppID(md)
	if policies == nil {
		if callerAppID == "" || callerAppID == o.appID {
			return nil
		}
	} else if policies.SelfCallExempt(o.appID, callerAppID, &o.selfCallerWarned) {
		return nil
	}
	if workflowacl.IsCompletionEvent(parsedAddEvent) {
		return o.checkCompletionSender(ctx, callerAppID, parsedAddEvent, md)
	}

	operation, err := workflowacl.WorkflowOperationFromMethod(method, parsedAddEvent)
	if err != nil {
		log.Warnf("Workflow actor '%s': workflow access policy denied call '%s': could not derive operation from request: %v", o.actorID, method, err)
		diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeWorkflow), method)
		return status.Errorf(codes.PermissionDenied, "%s: malformed request for method '%s'", workflowacl.DeniedMessageBase, method)
	}
	if operation == "" {
		// Non-subject methods (reminders, internal protocol) are only valid
		// from the local daprd. Cross-app callers cannot invoke them.
		log.Warnf("Workflow actor '%s': workflow access policy denied cross-app call to non-subject method '%s' from app '%s'", o.actorID, method, callerAppID)
		diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeWorkflow), method)
		return status.Errorf(codes.PermissionDenied, "%s: app '%s' cannot invoke method '%s'", workflowacl.DeniedMessageBase, callerAppID, method)
	}

	if policies == nil {
		return nil
	}

	if callerAppID == "" {
		log.Warnf("Workflow actor '%s': workflow access policy denied call '%s' with missing caller identity", o.actorID, method)
		diag.DefaultMonitoring.WorkflowACLActionDenied("", string(workflowacl.OperationTypeWorkflow), string(operation))
		return status.Errorf(codes.PermissionDenied, "%s: caller identity missing on workflow '%s' operation", workflowacl.DeniedMessageBase, operation)
	}

	name, history, err := o.workflowNameForOperation(ctx, method, data, preLoadedMeta)
	if err != nil {
		log.Errorf("Workflow actor '%s': failed to resolve workflow name for policy check on '%s': %v", o.actorID, method, err)
		return status.Error(codes.Internal, "failed to evaluate workflow access policy")
	}

	allowed, reason := policies.Evaluate(callerAppID, workflowacl.OperationTypeWorkflow, operation, name, history, o.signing.Enabled())
	if !allowed {
		log.Warnf("Workflow actor '%s': workflow access policy denied app '%s' operation '%s' on '%s' (reason=%s)", o.actorID, callerAppID, operation, name, reason)
		diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeWorkflow), string(operation))
		return status.Errorf(codes.PermissionDenied, "%s: app '%s' operation '%s' on workflow '%s' (instance '%s')", workflowacl.DeniedMessageBase, callerAppID, operation, name, o.actorID)
	}

	// A create under the ID of a completed instance replaces it. When that
	// instance is of another workflow, the caller removes a workflow its
	// schedule rule does not cover, so it must be allowed to purge it too.
	if method == todo.CreateWorkflowInstanceMethod {
		_, ometa, lerr := o.loadInternalState(ctx)
		if lerr != nil {
			log.Errorf("Workflow actor '%s': failed to load state for policy check on '%s': %v", o.actorID, method, lerr)
			return status.Error(codes.Internal, "failed to evaluate workflow access policy")
		}
		if stored := ometa.GetName(); ometa != nil && stored != name {
			if ok, _ := policies.Evaluate(callerAppID, workflowacl.OperationTypeWorkflow, wfaclapi.WorkflowOperationPurge, stored, nil, o.signing.Enabled()); !ok {
				log.Warnf("Workflow actor '%s': workflow access policy denied app '%s' replacing an instance of '%s' with '%s'", o.actorID, callerAppID, stored, name)
				diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeWorkflow), string(operation))
				return status.Errorf(codes.PermissionDenied, "%s: app '%s' operation '%s' on instance '%s', which exists as another workflow", workflowacl.DeniedMessageBase, callerAppID, operation, o.actorID)
			}
		}
	}

	diag.DefaultMonitoring.WorkflowACLActionAllowed(callerAppID, string(workflowacl.OperationTypeWorkflow), string(operation))
	return nil
}

// checkCompletionSender admits an activity result or child workflow outcome
// from another app only when this workflow dispatched that task to the app.
// A completion is the reply to the workflow's own request, so no policy rule
// describes it, and any other app sending one is denied.
func (o *orchestrator) checkCompletionSender(ctx context.Context, callerAppID string, e *backend.HistoryEvent, md map[string]*internalsv1pb.ListStringValue) error {
	state, _, err := o.loadInternalState(ctx)
	if err != nil {
		log.Errorf("Workflow actor '%s': failed to load state for completion sender check: %v", o.actorID, err)
		return status.Error(codes.Internal, "failed to evaluate workflow access policy")
	}
	// No instance: there is nothing a completion could change, and admission
	// reports it gone so the sender stops re-delivering.
	if state == nil {
		return nil
	}

	step, _ := resolves(e)
	dispatch := state.FindHistoryEventByID(step.id)
	if dispatch.GetTaskScheduled() != nil || dispatch.GetChildWorkflowInstanceCreated() != nil {
		target := dispatch.GetRouter().GetTargetAppID()
		if target == "" {
			target = o.appID
		}
		if target == callerAppID {
			return nil
		}
	}

	// A child's result that admission acknowledges without effect, such as
	// one from before a ContinueAsNew or for a finished workflow, or answers
	// as not found, passes so the child stops re-sending it. Not an
	// activity's: dropping one releases the instance ID reuse guard, and its
	// sender falls back to a result reminder, which admission checks against
	// the dispatched app.
	if e.GetChildWorkflowInstanceCompleted() != nil || e.GetChildWorkflowInstanceFailed() != nil {
		if a := o.classifyEvent(e, state, senderFromMetadata(md), false); a.reason != "" || errors.Is(a.err, api.ErrInstanceNotFound) {
			return nil
		}
	}

	log.Warnf("Workflow actor '%s': workflow access policy denied %s result for task %d from app '%s', which the task was not dispatched to", o.actorID, step.kind, step.id, callerAppID)
	diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, string(workflowacl.OperationTypeWorkflow), todo.AddWorkflowEventMethod)
	return status.Errorf(codes.PermissionDenied, "%s: app '%s' was not dispatched task %d of workflow instance '%s'", workflowacl.DeniedMessageBase, callerAppID, step.id, o.actorID)
}

// workflowNameForOperation returns the workflow name for the policy check
// and (when available) the propagated history that should gate `requires`.
// Schedule (CreateWorkflowInstance) carries the name and propagated history
// on the request itself; every other operation resolves the name from the
// target instance's recorded state. An operation on a nonexistent instance
// resolves to an empty name, so only `name: "*"` rules can match it
// (fail-closed by construction). Only schedule carries propagated history;
// for all other operations history is nil and any rule with a `requires`
// block will fail-closed.
func (o *orchestrator) workflowNameForOperation(ctx context.Context, method string, data []byte, preLoadedMeta *backend.WorkflowMetadata) (string, *protos.PropagatedHistory, error) {
	if method == todo.CreateWorkflowInstanceMethod {
		return workflowacl.WorkflowNameFromCreateRequest(data)
	}

	if preLoadedMeta != nil {
		return preLoadedMeta.GetName(), nil, nil
	}

	_, ometa, err := o.loadInternalState(ctx)
	if err != nil {
		return "", nil, err
	}
	if ometa == nil {
		return "", nil, nil
	}
	return ometa.GetName(), nil, nil
}
