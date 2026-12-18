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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	commonv1pb "github.com/dapr/dapr/pkg/proto/common/v1"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api/protos"
)

// Test_watchCompletionAcknowledges covers both sides of a rolling upgrade
// from the watcher's side. The watcher always announces acknowledgements. It
// acknowledges a completion only when the executor actor stamped a delivery
// ID, which an executor actor from a build without acknowledgements does not
// do, and which would reject the unknown method.
func Test_watchCompletionAcknowledges(t *testing.T) {
	t.Parallel()

	for name, delivery := range map[string]string{
		"executor that holds until acknowledged": "d-1",
		"executor from an older build":           "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			data, err := proto.Marshal(&protos.ActivityResponse{Result: wrapperspb.String("done")})
			require.NoError(t, err)

			var lock sync.Mutex
			var announced bool
			var acks []string
			routerFake := routerfake.New().
				WithCallStreamFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest, stream func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
					lock.Lock()
					_, announced = req.GetMetadata()[executor.MetadataWatchAcks]
					lock.Unlock()
					res := &internalsv1pb.InternalInvokeResponse{
						Status:  &internalsv1pb.Status{},
						Headers: map[string]*internalsv1pb.ListStringValue{},
						Message: &commonv1pb.InvokeResponse{Data: &anypb.Any{Value: data}},
					}
					if delivery != "" {
						res.Headers[executor.MetadataDelivery] = &internalsv1pb.ListStringValue{Values: []string{delivery}}
					}
					_, serr := stream(res)
					return serr
				}).
				WithCallFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
					if req.GetMessage().GetMethod() == executor.MethodAck {
						lock.Lock()
						acks = append(acks, req.GetMetadata()[executor.MetadataDelivery].GetValues()[0])
						lock.Unlock()
					}
					return &internalsv1pb.InternalInvokeResponse{}, nil
				})
			be, err := NewClusterTasksBackend(ClusterTasksBackendOptions{
				Actors: actorsfake.New().WithRouter(func(context.Context) (router.Interface, error) {
					return routerFake, nil
				}),
				ExecutorActorType: moveTestExecutorType,
				Pending:           pending.New(),
			})
			require.NoError(t, err)

			var resp protos.ActivityResponse
			require.NoError(t, be.watchCompletion(t.Context(), executor.TaskTypeActivity, "wf::0::0", &resp, nil))
			assert.Equal(t, "done", resp.GetResult().GetValue())

			lock.Lock()
			assert.True(t, announced, "the watch request must announce acknowledgements")
			lock.Unlock()
			if delivery == "" {
				assert.Never(t, func() bool {
					lock.Lock()
					defer lock.Unlock()
					return len(acks) > 0
				}, 300*time.Millisecond, 10*time.Millisecond, "a completion without a delivery ID must not be acknowledged")
				return
			}
			assert.Eventually(t, func() bool {
				lock.Lock()
				defer lock.Unlock()
				return len(acks) == 1 && acks[0] == delivery
			}, 5*time.Second, 10*time.Millisecond)
		})
	}
}

// Test_ackRetriedUntilItArrives: the acknowledgement of a completion received
// on a watch stream fails a few times, as when the executor actor's daprd
// cannot be reached for longer than one attempt's timeout. It is retried
// until it arrives, and not after, so the executor actor does not keep the
// completion for good.
func Test_ackRetriedUntilItArrives(t *testing.T) {
	t.Parallel()

	data, err := proto.Marshal(&protos.ActivityResponse{Result: wrapperspb.String("done")})
	require.NoError(t, err)

	const failures = 3
	var lock sync.Mutex
	var attempts int
	routerFake := routerfake.New().
		WithCallStreamFn(func(_ context.Context, _ *internalsv1pb.InternalInvokeRequest, stream func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
			_, serr := stream(&internalsv1pb.InternalInvokeResponse{
				Status: &internalsv1pb.Status{},
				Headers: map[string]*internalsv1pb.ListStringValue{
					executor.MetadataDelivery: {Values: []string{"d-1"}},
				},
				Message: &commonv1pb.InvokeResponse{Data: &anypb.Any{Value: data}},
			})
			return serr
		}).
		WithCallFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			if req.GetMessage().GetMethod() == executor.MethodAck {
				lock.Lock()
				defer lock.Unlock()
				attempts++
				if attempts <= failures {
					return nil, errors.New("the executor actor's daprd is unreachable")
				}
			}
			return &internalsv1pb.InternalInvokeResponse{}, nil
		})
	be, err := NewClusterTasksBackend(ClusterTasksBackendOptions{
		Actors: actorsfake.New().WithRouter(func(context.Context) (router.Interface, error) {
			return routerFake, nil
		}),
		ExecutorActorType: moveTestExecutorType,
		Pending:           pending.New(),
	})
	require.NoError(t, err)

	var resp protos.ActivityResponse
	require.NoError(t, be.watchCompletion(t.Context(), executor.TaskTypeActivity, "wf::0::0", &resp, nil))

	assert.Eventually(t, func() bool {
		lock.Lock()
		defer lock.Unlock()
		return attempts == failures+1
	}, 10*time.Second, 10*time.Millisecond, "the acknowledgement was not retried until it arrived")
	assert.Never(t, func() bool {
		lock.Lock()
		defer lock.Unlock()
		return attempts > failures+1
	}, 500*time.Millisecond, 10*time.Millisecond, "the acknowledgement was retried after it arrived")
}

// Test_ackNotRetriedToOwnerWithoutAcks: the key's owner runs a build without
// acknowledgements and answers the ack as an unknown method. It is not
// retried.
func Test_ackNotRetriedToOwnerWithoutAcks(t *testing.T) {
	t.Parallel()

	var acks atomic.Int32
	routerFake := routerfake.New().
		WithCallFn(func(_ context.Context, req *internalsv1pb.InternalInvokeRequest) (*internalsv1pb.InternalInvokeResponse, error) {
			if req.GetMessage().GetMethod() == executor.MethodAck {
				acks.Add(1)
				return nil, errors.New("unknown method: " + executor.MethodAck)
			}
			return &internalsv1pb.InternalInvokeResponse{}, nil
		})
	be, err := NewClusterTasksBackend(ClusterTasksBackendOptions{
		Actors: actorsfake.New().WithRouter(func(context.Context) (router.Interface, error) {
			return routerFake, nil
		}),
		ExecutorActorType: moveTestExecutorType,
		Pending:           pending.New(),
	})
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		be.ackDelivery(t.Context(), executor.TaskTypeActivity, "wf::0::0", "d-1")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the acknowledgement was retried to an owner without acknowledgements")
	}
	assert.Equal(t, int32(1), acks.Load())
}
