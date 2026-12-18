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

package actors

import (
	"context"
	"errors"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
)

// completeDurably delivers a result with deliver and answers the worker only
// once the result is saved.
//
// The work item that took the result hands its Durable to the call through
// abe.durables: on this daprd when the result was delivered here, and as the
// owner's answer when it was forwarded to the daprd that owns the task. A
// result that no work item took is answered at once, as before: it was
// discarded as stale, fed a workflow that continues as new, or reached a
// daprd that does not wait for saves. So is an activity result from a worker
// that did not advertise WORKER_CAPABILITY_ACTIVITY_COMPLETION_WAITS_FOR_SAVE,
// whose work item hands over no Durable.
//
// A delivery attempt that failed may still have reached the daprd that owns
// the task, which took the result before its answer was lost. A retry then
// finds no work item waiting for it and cannot learn whether that result was
// saved, so it is answered Aborted rather than as a result no work item took.
// An attempt whose error shows that it delivered nothing does not count:
// errNotDelivered marks it. Neither does an attempt of an activity result: it
// is kept until a waiter takes it (see completeTask), so an attempt whose
// answer was lost either gave it to its waiter, whose activity actor saves it
// or runs the activity again, or left nothing behind. Answering Aborted would
// only make the worker report it again, to wait for a taker that is gone.
func (abe *Actors) completeDurably(ctx context.Context, taskType, key, token string, deliver func() error) error {
	receipt := abe.durables.Expect(taskType, key, token)
	var failed bool
	err := abe.callWithBackoff(ctx, func() error {
		derr := deliver()
		if derr != nil && taskType != executor.TaskTypeActivity && !errors.Is(derr, errNotDelivered) {
			failed = true
		}
		return derr
	})
	durable := receipt.Close()
	if err != nil {
		return ignoreUnknownTask(err)
	}
	if durable == nil {
		if failed {
			return status.Error(codes.Aborted, "result may not have been saved: an earlier attempt to deliver it failed")
		}
		return nil
	}
	if err := waitDurable(ctx, durable); err != nil {
		return err
	}
	// Not a gRPC server context when called in-process.
	_ = grpc.SetHeader(ctx, metadata.Pairs(todo.DurableHeader, "true"))
	return nil
}

func waitDurable(ctx context.Context, durable *todo.Durable) error {
	// A save that settled as ctx ended is still reported as saved.
	select {
	case <-durable.Done():
	default:
		select {
		case <-durable.Done():
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		}
	}
	if err := durable.Err(); err != nil {
		return status.Errorf(codes.Aborted, "result was not saved: %s", err)
	}
	return nil
}
