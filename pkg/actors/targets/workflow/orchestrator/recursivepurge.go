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
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	workflowacl "github.com/dapr/dapr/pkg/acl/workflow"
	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	wfenginestate "github.com/dapr/dapr/pkg/runtime/wfengine/state"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/durabletask-go/backend/runtimestate"
)

// recursivePurgeWorkflowState handles the RecursivePurgeWorkflowStateMethod
// actor invocation. It is the entry point for "delegate this whole subtree's
// purge to me" — invoked either by a same-app caller cleaning a sub-tree of
// workflows or by a remote daprd's `Actors.PurgeWorkflowStateRecursive` for a
// cross-app sub-orchestration. The handler walks this workflow's children,
// recursively invokes itself on each child's owning actor (same-app local,
// or cross-app via the per-app workflow actor type), then cleans up its own
// state. Returns the total number of instances deleted, encoded as a
// `protos.PurgeInstancesResponse`.
//
// This mirrors the recursive-terminate model: each app handles its own
// subtree using local actor invocations, with a single cross-app hop at each
// app boundary.
func (o *orchestrator) recursivePurgeWorkflowState(ctx context.Context, meta map[string]*internalsv1pb.ListStringValue) ([]byte, error) {
	// A purge refused for owed sent events keeps the actor active, so a
	// delivery in flight can still record what it delivered.
	keep := false
	defer func() {
		if !keep {
			o.deactivate(o, deactivationReasonWorkflowDriven)
		}
	}()

	v, ok := meta[todo.MetadataPurgeForce]
	force := ok && len(v.GetValues()) > 0 && v.GetValues()[0] == "true"
	log.Debugf("Workflow actor '%s': recursive purge (force=%v)", o.actorID, force)

	state, _, err := o.loadInternalState(ctx)
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, api.ErrInstanceNotFound
	}

	// A parent purging its children names itself. An instance recorded as a
	// child in the caller's history which is not its child (a rerun copies
	// child IDs its caller chose) is reported as gone and left alone.
	// Instance IDs are per app: the caller must also be the parent's app.
	if v := meta[todo.MetadataSenderInstanceID].GetValues(); len(v) > 0 && v[0] != "" &&
		!o.isParent(state, v[0], o.senderAppID(workflowacl.CallerAppID(meta), namedAppID(meta))) {
		log.Warnf("Workflow actor '%s': ignoring recursive purge from workflow '%s', which is not its parent", o.actorID, v[0])
		return nil, api.ErrInstanceNotFound
	}

	if !force {
		// Set before any refusal: a running sender owes its sends too.
		keep = state.HasOutbox()
		if o.rstate.GetStalled() != nil {
			return nil, api.ErrStalled
		}
		if !runtimestate.IsCompleted(o.rstate) || state.ParentNotifyPending {
			return nil, api.ErrNotCompleted
		}
		if state.HasOutbox() {
			return nil, api.ErrNotCompleted
		}
	}

	deleted := int32(0)

	for _, child := range collectChildren(state.History) {
		actorType := o.childWorkflowActorType(child)

		var count int32
		count, err = o.invokeRecursivePurge(ctx, actorType, child.instanceID, force)
		deleted += count
		if err != nil {
			// Actor invocation surfaces api.ErrInstanceNotFound as a wire string;
			// match by suffix to keep recursive purge idempotent against children
			// that were already purged out-of-band.
			if strings.HasSuffix(err.Error(), api.ErrInstanceNotFound.Error()) {
				continue
			}
			return nil, fmt.Errorf("failed to purge child workflow %q: %w", child.instanceID, err)
		}
	}

	if err = o.ordering.Purged(ctx, state); err != nil {
		return nil, err
	}
	if err = o.cleanupWorkflowStateInternal(ctx, state, true); err != nil {
		return nil, err
	}
	deleted++

	resp, err := proto.Marshal(&protos.PurgeInstancesResponse{DeletedInstanceCount: deleted})
	if err != nil {
		return nil, fmt.Errorf("failed to encode recursive purge response: %w", err)
	}
	return resp, nil
}

// invokeRecursivePurge invokes RecursivePurgeWorkflowStateMethod on the actor
// at (actorType, instanceID) and decodes the count from its response.
func (o *orchestrator) invokeRecursivePurge(ctx context.Context, actorType, instanceID string, force bool) (int32, error) {
	req := internalsv1pb.
		NewInternalInvokeRequest(todo.RecursivePurgeWorkflowStateMethod).
		WithActor(actorType, instanceID).
		WithContentType(invokev1.ProtobufContentType)

	md := map[string][]string{
		todo.MetadataSenderInstanceID: {o.actorID},
		todo.MetadataSenderAppID:      {o.appID},
	}
	if force {
		md[todo.MetadataPurgeForce] = []string{"true"}
	}
	req = req.WithMetadata(md)

	resp, err := o.router.Call(ctx, req)
	if err != nil {
		return 0, err
	}

	var r protos.PurgeInstancesResponse
	if err := proto.Unmarshal(resp.GetMessage().GetData().GetValue(), &r); err != nil {
		return 0, fmt.Errorf("failed to decode recursive purge response from %s: %w", actorType, err)
	}
	return r.GetDeletedInstanceCount(), nil
}

type childRef struct {
	instanceID  string
	targetAppID string
	name        string
}

// isRemoteApp reports whether appID names an app other than this one. An
// empty app ID carries no routing target, so the local app owns it.
func (o *orchestrator) isRemoteApp(appID string) bool {
	return appID != "" && appID != o.appID
}

// childWorkflowActorType returns the workflow actor type hosting child: the
// local type unless the child is targeted at another app.
func (o *orchestrator) childWorkflowActorType(child childRef) string {
	if o.isRemoteApp(child.targetAppID) {
		return o.actorTypeBuilder.Workflow(child.targetAppID)
	}
	return o.actorType
}

// collectChildren scans history for ChildWorkflowInstanceCreated events,
// preserving each child's hosting app id (from the event's Router) so the
// recursive purge can dispatch cross-app correctly.
func collectChildren(events []*backend.HistoryEvent) []childRef {
	seen := make(map[string]struct{}, len(events))
	out := make([]childRef, 0, len(events))
	for _, e := range events {
		c := e.GetChildWorkflowInstanceCreated()
		if c == nil {
			continue
		}
		if _, dup := seen[c.GetInstanceId()]; dup {
			continue
		}
		seen[c.GetInstanceId()] = struct{}{}
		ref := childRef{instanceID: c.GetInstanceId(), name: c.GetName()}
		if r := e.GetRouter(); r != nil {
			ref.targetAppID = r.GetTargetAppID()
		}
		out = append(out, ref)
	}
	return out
}

// isParent reports whether the workflow instanceID of the app callerAppID is
// the parent recorded for this instance. An empty app is this app.
func (o *orchestrator) isParent(state *wfenginestate.State, instanceID, callerAppID string) bool {
	parent := o.getExecutionStartedEvent(state).GetParentInstance()
	return parent != nil &&
		parent.GetWorkflowInstance().GetInstanceId() == instanceID &&
		cmp.Or(parent.GetAppID(), o.appID) == cmp.Or(callerAppID, o.appID)
}

// senderAppID returns the app of the workflow that sent a request. A caller
// identity of another app was verified by mTLS and wins. One of this app is
// what the actor router stamps on any request it dispatches locally, a remote
// one without mTLS included, so the app the sender named is used instead.
func (o *orchestrator) senderAppID(callerAppID, namedAppID string) string {
	if callerAppID != "" && callerAppID != o.appID {
		return callerAppID
	}
	return namedAppID
}

// namedAppID returns the app the sender of a request named as its own.
func namedAppID(md map[string]*internalsv1pb.ListStringValue) string {
	if v := md[todo.MetadataSenderAppID].GetValues(); len(v) > 0 {
		return v[0]
	}
	return ""
}
