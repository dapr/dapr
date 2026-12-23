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

package messages

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
	"github.com/dapr/kit/ptr"
)

// Test_CallAddEventStateMessage_ChildCompletionNotFoundIsTerminal pins that a
// parent refusing a child completion with api.ErrInstanceNotFound (purged,
// tombstoned, or a dropped straggler after ContinueAsNew) is terminal: the
// dispatch is treated as delivered so the child's turn commits instead of
// redelivering forever, where a later redelivery can collide with a reused
// task id and be misread as tampering. Any other error keeps the dispatch
// failed so the turn retries.
func Test_CallAddEventStateMessage_ChildCompletionNotFoundIsTerminal(t *testing.T) {
	t.Parallel()

	newMsg := func() *backend.WorkflowRuntimeStateMessage {
		return &backend.WorkflowRuntimeStateMessage{
			TargetInstanceId: "parent-instance",
			HistoryEvent: &backend.HistoryEvent{
				EventId: 5,
				EventType: &protos.HistoryEvent_ChildWorkflowInstanceCompleted{
					ChildWorkflowInstanceCompleted: &protos.ChildWorkflowInstanceCompletedEvent{
						TaskScheduledId: 1,
					},
				},
			},
		}
	}

	newMessages := func(callErr error) (*Messages, *int) {
		calls := new(int)
		return &Messages{
			AppID:     "app",
			ActorID:   "child-instance",
			ActorType: "dapr.internal.default.app.workflow",
			Router: routerfake.New().WithCallFn(func(context.Context, *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
				*calls++
				return nil, callErr
			}),
		}, calls
	}

	t.Run("instance not found is treated as delivered", func(t *testing.T) {
		t.Parallel()
		m, calls := newMessages(errors.New("failed to invoke method 'AddWorkflowEvent' on actor 'parent-instance': no such instance exists"))
		res := m.CallAddEventStateMessage(t.Context(), []*backend.WorkflowRuntimeStateMessage{newMsg()}, nil)
		require.NoError(t, res.Err)
		assert.Empty(t, res.FailedEventIDs)
		assert.Equal(t, 1, *calls)
	})

	t.Run("permission denied keeps the dispatch failed", func(t *testing.T) {
		t.Parallel()
		m, calls := newMessages(status.Error(codes.PermissionDenied, "workflow access policy denied"))
		res := m.CallAddEventStateMessage(t.Context(), []*backend.WorkflowRuntimeStateMessage{newMsg()}, nil)
		require.Error(t, res.Err, "a policy can be reloaded; the completion must not be lost")
		assert.Len(t, res.FailedEventIDs, 1)
		assert.Equal(t, 1, *calls)
	})

	t.Run("other errors keep the dispatch failed", func(t *testing.T) {
		t.Parallel()
		m, calls := newMessages(errors.New("connection refused"))
		res := m.CallAddEventStateMessage(t.Context(), []*backend.WorkflowRuntimeStateMessage{newMsg()}, nil)
		require.Error(t, res.Err)
		assert.Len(t, res.FailedEventIDs, 1)
		assert.Equal(t, 1, *calls)
	})
}

// Test_CallAddEventStateMessage_SentEvent pins how a SendEvent delivery is
// routed and which errors drop it: it goes to the target's app, a target
// that does not exist or a request it can never accept (malformed, or over a
// gRPC size limit) drops the event instead of keeping it owed forever, and a
// target that denies the sender, is stalled or whose scheduler is full keeps
// it owed.
func Test_CallAddEventStateMessage_SentEvent(t *testing.T) {
	t.Parallel()

	newMsg := func() *backend.WorkflowRuntimeStateMessage {
		return &backend.WorkflowRuntimeStateMessage{
			TargetInstanceId: "target-instance",
			HistoryEvent: &backend.HistoryEvent{
				EventId:   -1,
				EventType: &protos.HistoryEvent_EventRaised{EventRaised: &protos.EventRaisedEvent{Name: "ping"}},
				Router:    &protos.TaskRouter{SourceAppID: "app-a", TargetAppID: ptr.Of("app-b")},
			},
		}
	}

	newMessages := func(callErr error) (*Messages, *string) {
		actorType := new(string)
		return &Messages{
			AppID:            "app-a",
			Namespace:        "default",
			ActorID:          "sender-instance",
			ActorType:        "dapr.internal.default.app-a.workflow",
			ActorTypeBuilder: common.NewActorTypeBuilder("default"),
			Router: routerfake.New().WithCallFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
				*actorType = req.GetActor().GetActorType()
				return nil, callErr
			}),
		}, actorType
	}

	t.Run("routes to the target app", func(t *testing.T) {
		t.Parallel()
		m, actorType := newMessages(nil)
		res := m.CallAddEventStateMessage(t.Context(), []*backend.WorkflowRuntimeStateMessage{newMsg()}, nil)
		require.NoError(t, res.Err)
		assert.Equal(t, "dapr.internal.default.app-b.workflow", *actorType)
	})

	t.Run("another namespace drops the event without a call", func(t *testing.T) {
		t.Parallel()
		m, actorType := newMessages(errors.New("must not be called"))
		msg := newMsg()
		msg.HistoryEvent.Router.TargetAppNamespace = ptr.Of("other")
		res := m.CallAddEventStateMessage(t.Context(), []*backend.WorkflowRuntimeStateMessage{msg}, nil)
		require.NoError(t, res.Err)
		assert.Empty(t, *actorType)
	})

	t.Run("this namespace is delivered", func(t *testing.T) {
		t.Parallel()
		m, actorType := newMessages(nil)
		msg := newMsg()
		msg.HistoryEvent.Router.TargetAppNamespace = ptr.Of("default")
		res := m.CallAddEventStateMessage(t.Context(), []*backend.WorkflowRuntimeStateMessage{msg}, nil)
		require.NoError(t, res.Err)
		assert.Equal(t, "dapr.internal.default.app-b.workflow", *actorType)
	})

	t.Run("an empty namespace is delivered", func(t *testing.T) {
		t.Parallel()
		m, actorType := newMessages(nil)
		msg := newMsg()
		msg.HistoryEvent.Router.TargetAppNamespace = ptr.Of("")
		res := m.CallAddEventStateMessage(t.Context(), []*backend.WorkflowRuntimeStateMessage{msg}, nil)
		require.NoError(t, res.Err)
		assert.Equal(t, "dapr.internal.default.app-b.workflow", *actorType)
	})

	for name, callErr := range map[string]error{
		"instance not found":    errors.New("failed to invoke method 'AddWorkflowEvent' on actor 'target-instance': no such instance exists"),
		"invalid argument":      status.Error(codes.InvalidArgument, "workflow actor 'target-instance': event type cannot be delivered to a workflow"),
		"received over the max": fmt.Errorf("failed to invoke target: %w", status.Error(codes.ResourceExhausted, "grpc: received message larger than max (5000000 vs. 4194304)")),
		"sent over the max":     status.Error(codes.ResourceExhausted, "trying to send message larger than max (5000000 vs. 4194304)"),
	} {
		t.Run(name+" drops the event", func(t *testing.T) {
			t.Parallel()
			m, _ := newMessages(callErr)
			res := m.CallAddEventStateMessage(t.Context(), []*backend.WorkflowRuntimeStateMessage{newMsg()}, nil)
			require.NoError(t, res.Err)
		})
	}

	for name, callErr := range map[string]error{
		"permission denied": status.Error(codes.PermissionDenied, "workflow access policy denied"),
		"stalled":           errors.New("failed to invoke method 'AddWorkflowEvent' on actor 'target-instance': " + api.ErrStalled.Error()),
		"other errors":      errors.New("connection refused"),
		"scheduler full":    status.Error(codes.ResourceExhausted, "etcdserver: mvcc: database space exceeded"),
	} {
		t.Run(name+" keeps the event owed", func(t *testing.T) {
			t.Parallel()
			m, _ := newMessages(callErr)
			res := m.CallAddEventStateMessage(t.Context(), []*backend.WorkflowRuntimeStateMessage{newMsg()}, nil)
			require.Error(t, res.Err)
		})
	}
}
