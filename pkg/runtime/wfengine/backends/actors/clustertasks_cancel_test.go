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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	actorsfake "github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/router"
	routerfake "github.com/dapr/dapr/pkg/actors/router/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
)

// Test_watchCompletionCancellationOfOtherType: an executor actor answers a
// watch stream with a cancellation that carries its task type. A cancellation
// of the colliding other task type must not cancel this task; one of this
// type, or one from an older build without a type, does. A cancellation the
// watcher takes is received without an error: on a local call the executor
// actor gets the callback's return as its send's, and would hand off a
// cancellation whose send failed.
func Test_watchCompletionCancellationOfOtherType(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		cancelType string
		cancels    bool
	}{
		"other task type": {cancelType: executor.TaskTypeWorkflow},
		"this task type":  {cancelType: executor.TaskTypeActivity, cancels: true},
		"older build":     {cancels: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var sendErr error
			routerFake := routerfake.New().
				WithCallStreamFn(func(_ context.Context, _ *internalsv1pb.InternalInvokeRequest, stream func(*internalsv1pb.InternalInvokeResponse) (bool, error)) error {
					res := &internalsv1pb.InternalInvokeResponse{
						Status:  &internalsv1pb.Status{Code: int32(codes.Aborted)},
						Headers: map[string]*internalsv1pb.ListStringValue{},
					}
					if tc.cancelType != "" {
						res.Headers[executor.MetadataTaskType] = &internalsv1pb.ListStringValue{Values: []string{tc.cancelType}}
					}
					_, sendErr = stream(res)
					return sendErr
				})
			be, err := NewClusterTasksBackend(ClusterTasksBackendOptions{
				Actors: actorsfake.New().WithRouter(func(context.Context) (router.Interface, error) {
					return routerFake, nil
				}),
				ExecutorActorType: moveTestExecutorType,
				Pending:           pending.New(),
			})
			require.NoError(t, err)

			err = be.watchCompletion(t.Context(), executor.TaskTypeActivity, "wf::0::0", new(protos.ActivityResponse), nil)
			if tc.cancels {
				require.ErrorIs(t, err, api.ErrTaskCancelled)
				assert.NoError(t, sendErr, "the watcher took the cancellation with an error")
				return
			}
			require.ErrorIs(t, err, errWrongTaskType)
			assert.NotErrorIs(t, err, api.ErrTaskCancelled)
		})
	}
}
