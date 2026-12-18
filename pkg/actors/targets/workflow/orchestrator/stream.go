/*
Copyright 2025 The Dapr Authors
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
	"context"
	"fmt"
	"net/http"

	"google.golang.org/protobuf/types/known/anypb"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/common/pendingstart"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
)

func (o *orchestrator) handleStream(ctx context.Context,
	req *internalsv1pb.InternalInvokeRequest,
	stream func(*internalsv1pb.InternalInvokeResponse) (bool, error),
	unlock context.CancelFunc,
) (bool, error) {
	if m := req.GetMessage().GetMethod(); m != todo.WaitForRuntimeStatus {
		return false, fmt.Errorf("unsupported stream method: %s", m)
	}

	// Load state once and reuse for both the access policy check (workflow
	// name) and the stream response.
	state, ometa, err := o.loadInternalState(ctx)
	if err != nil {
		return false, err
	}

	if aerr := o.checkAccessPolicy(ctx, req.GetMessage().GetMethod(), req.GetMessage().GetData().GetValue(), nil, ometa, req.GetMetadata()); aerr != nil {
		return false, aerr
	}

	o.redriveOverduePendingStart(state)

	// A one-shot metadata fetch (cross-app GetWorkflowMetadata) must never
	// park the stream: reply with the current metadata, or a not-found status
	// when the instance does not exist. Nonexistence is conveyed in the
	// response status rather than an error because stream errors are treated
	// as transient and retried by the actor routers on both sides.
	if v, ok := req.GetMetadata()[todo.MetadataFetchOnly]; ok && len(v.GetValues()) > 0 && v.GetValues()[0] == "true" {
		if ometa == nil {
			_, err = stream(&internalsv1pb.InternalInvokeResponse{
				Status: &internalsv1pb.Status{Code: http.StatusNotFound},
			})
			return false, err
		}
		arstate, aerr := anypb.New(ometa)
		if aerr != nil {
			return false, aerr
		}
		_, err = stream(&internalsv1pb.InternalInvokeResponse{
			Status:  &internalsv1pb.Status{Code: http.StatusOK},
			Message: &commonv1pb.InvokeResponse{Data: arstate},
		})
		return false, err
	}

	// A caller gating instance ID reuse asks for the whole subtree to be
	// verified terminal, not just this workflow: recurse into children before
	// replying. Older daprds never send the flag and older callers are
	// unaffected by it, so the recursion degrades to a direct status check
	// across a version boundary rather than failing.
	if v, ok := req.GetMetadata()[todo.MetadataCheckSubtreeTerminal]; ok && len(v.GetValues()) > 0 && v.GetValues()[0] == "true" {
		resp, verr := o.subtreeTerminalResponse(ctx, state, ometa)
		if verr != nil {
			return false, verr
		}
		if resp != nil {
			_, err = stream(resp)
			return false, err
		}
	}

	if ometa != nil {
		var arstate *anypb.Any
		arstate, err = anypb.New(ometa)
		if err != nil {
			return false, err
		}

		var ok bool
		ok, err = stream(&internalsv1pb.InternalInvokeResponse{
			Status:  &internalsv1pb.Status{Code: http.StatusOK},
			Message: &commonv1pb.InvokeResponse{Data: arstate},
		})
		// Short-circuit when the workflow is already in a terminal state.
		if err != nil || ok || api.WorkflowMetadataIsComplete(ometa) {
			// An actor still delivering sent events stays active so the
			// delivery can record what it delivered.
			if api.WorkflowMetadataIsComplete(ometa) && !o.owesSends() {
				o.deactivate(o, deactivationReasonWorkflowDriven)
			}
			return false, err
		}
	}

	idx := o.streamIDx
	o.streamIDx++

	sf := &streamFn{
		fn:    stream,
		errCh: make(chan error, 1),
	}
	defer sf.done.Store(true)

	o.streamFns[idx] = sf

	if pending := pendingstart.Event(state); pending != nil {
		defer o.redriveWhenOverdue(pending, sf)()
	}

	// unlock this orchestrator actor.
	unlock()

	select {
	case <-ctx.Done():
		return true, ctx.Err()
	case err = <-sf.errCh:
		return true, err
	}
}
