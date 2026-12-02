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

package grpc

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/security/spiffe"
)

const workflowACLDeniedMsg = "access denied by workflow access policy"

// Per-operation enforcement happens inside the actor itself (orchestrator /
// activity targets) so the workflow name is resolved against locked state
// without a TOCTOU race. This handler only authenticates the caller and
// stamps identity for the in-actor check.
func (a *api) callActorValidateWorkflowACL(ctx context.Context, in *internalv1pb.InternalInvokeRequest) error {
	if err := a.checkActorCallerNamespace(ctx); err != nil {
		return err
	}

	if _, isWorkflowOrActivityActor := workflowacl.ParseActorType(in.GetActor().GetActorType()); !isWorkflowOrActivityActor {
		return a.validateSameAppInternalActor(ctx, in.GetActor().GetActorType(), "invoke")
	}

	policies := a.workflowAccessPolicies.Load()
	callerAppID, callerNamespace, err := a.extractCallerIdentity(ctx)
	if err != nil {
		// Identity extraction only fails if mTLS is missing. If there are
		// no policies, allow the call (backward compatible).
		if policies == nil {
			return nil
		}
		return err
	}

	if policies == nil {
		return nil
	}

	workflowacl.SetCallerIdentity(in, callerAppID, callerNamespace)
	return nil
}

// Actors are scoped to a namespace: the router only dials hosts in its own
// namespace, so a peer from another namespace is never a legitimate caller of
// any actor type, whether or not a workflow access policy is loaded. Without
// a peer identity (mTLS off) there is no namespace to check.
func (a *api) checkActorCallerNamespace(ctx context.Context) error {
	peer, ok, err := spiffe.FromGRPCContext(ctx)
	if err != nil {
		a.logger.Errorf("Failed to extract the caller identity of an actor call: %v", err)
		return status.Error(codes.Internal, "failed to extract caller identity")
	}
	if !ok || peer.Namespace() == a.Namespace() {
		return nil
	}

	a.logger.Warnf("Denied actor call from namespace '%s' (this daprd is in '%s')", peer.Namespace(), a.Namespace())
	return status.Error(codes.PermissionDenied, "actors cannot be called across namespaces")
}

// Reminders are scheduled internally by the workflow engine on the same
// daprd that owns the actor. Cross-app callers cannot legitimately reach
// this endpoint; when policies are loaded, only the local daprd is
// permitted to invoke workflow/activity reminders.
func (a *api) callActorReminderValidateWorkflowACL(ctx context.Context, in *internalv1pb.Reminder) error {
	if _, isWorkflowOrActivityActor := workflowacl.ParseActorType(in.GetActorType()); !isWorkflowOrActivityActor {
		return a.validateSameAppInternalActor(ctx, in.GetActorType(), "reminder")
	}

	policies := a.workflowAccessPolicies.Load()
	if policies == nil {
		// Only replicas of this app forward a reminder, with or without a
		// policy.
		return a.validateSameAppInternalActor(ctx, in.GetActorType(), "reminder")
	}

	callerAppID, callerNamespace, err := a.extractCallerIdentity(ctx)
	if err != nil {
		return err
	}

	if nsErr := a.checkNamespace(callerNamespace); nsErr != nil {
		return nsErr
	}

	if callerAppID != a.AppID() {
		a.logger.Warnf("Workflow access policy denied cross-app reminder invocation from app '%s'", callerAppID)
		diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, "reminder", "invoke")
		return status.Errorf(codes.PermissionDenied, workflowACLDeniedMsg)
	}

	diag.DefaultMonitoring.WorkflowACLActionAllowed(callerAppID, "reminder", "invoke")
	return nil
}

// Reserved internal actor types other than workflow and activity (executor,
// retentioner) are only ever called by daprds of the same app, so callers
// from another app or namespace are denied whether or not policies are
// loaded. Without mTLS there is no caller identity, so these calls are
// denied when a policy is loaded and allowed otherwise.
func (a *api) validateSameAppInternalActor(ctx context.Context, actorType, operation string) error {
	if !workflowacl.IsInternalActorType(actorType) {
		return nil
	}

	// Without mTLS there is no caller identity to check. That is allowed as
	// before when no policy is loaded, and denied when one is, matching the
	// workflow and activity actors.
	policies := a.workflowAccessPolicies.Load()
	if _, ok, err := spiffe.FromGRPCContext(ctx); err == nil && !ok && policies == nil {
		return nil
	}

	callerAppID, callerNamespace, err := a.extractCallerIdentity(ctx)
	if err != nil {
		return err
	}

	if nsErr := a.checkNamespace(callerNamespace); nsErr != nil {
		return nsErr
	}

	if callerAppID != a.AppID() {
		a.logger.Warnf("Denied cross-app call to reserved internal actor type '%s' from app '%s'", actorType, callerAppID)
		diag.DefaultMonitoring.WorkflowACLActionDenied(callerAppID, "internal", operation)
		return status.Errorf(codes.PermissionDenied, workflowacl.DeniedInternalActorMessage, actorType)
	}

	// Same-app calls are the normal traffic between replicas; only count them
	// as policy evaluations when a policy is loaded.
	if policies != nil {
		diag.DefaultMonitoring.WorkflowACLActionAllowed(callerAppID, "internal", operation)
	}
	return nil
}

// extractCallerIdentity extracts the caller's app ID and namespace from the
// SPIFFE ID in the mTLS peer certificate.
func (a *api) extractCallerIdentity(ctx context.Context) (appID, namespace string, err error) {
	spiffeID, ok, err := spiffe.FromGRPCContext(ctx)
	if err != nil {
		a.logger.Errorf("Workflow access policy failed to extract caller identity: %v", err)
		return "", "", status.Error(codes.Internal, "workflow access policy: failed to extract caller identity")
	}
	if !ok {
		return "", "", status.Error(codes.PermissionDenied, workflowACLDeniedMsg)
	}

	return spiffeID.AppID(), spiffeID.Namespace(), nil
}

// checkNamespace denies calls from a namespace other than this daprd's.
func (a *api) checkNamespace(callerNamespace string) error {
	if callerNamespace != "" && callerNamespace != a.Namespace() {
		a.logger.Warnf("Workflow access policy denied cross-namespace call (caller namespace '%s' != target namespace '%s')", callerNamespace, a.Namespace())
		return status.Errorf(codes.PermissionDenied, workflowACLDeniedMsg)
	}
	return nil
}
