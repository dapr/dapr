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

package namespaces

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/diagridio/go-etcd-cron/api"
	frameworkfake "github.com/diagridio/go-etcd-cron/tests/framework/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
)

// Test_NamespaceFailedAdd registers a stream whose prefix registration the
// cron rejects (as go-etcd-cron does for an empty prefix list, which a watch
// accepting only actor reminders with no actor types produces) and asserts
// only that stream is closed: a failed add must not stop the namespace's
// connections loop, which would cancel the pool and restart the whole
// scheduler server, dropping every stream of every namespace.
func Test_NamespaceFailedAdd(t *testing.T) {
	t.Parallel()

	var cancelCalled atomic.Pointer[error]
	errRejected := errors.New("no prefixes provided")
	connLoop := New(Options{
		Cron: frameworkfake.New().WithDeliverablePrefixes(func(_ context.Context, ps ...string) (context.CancelCauseFunc, error) {
			if len(ps) == 0 {
				return nil, errRejected
			}
			return func(error) {}, nil
		}),
		CancelPool: func(err error) {
			cancelCalled.Store(&err)
		},
	})

	errCh := make(chan error)
	go func() { errCh <- connLoop.Run(t.Context()) }()
	t.Cleanup(func() {
		select {
		case <-time.After(time.Second * 5):
			require.Fail(t, "timeout")
		case err := <-errCh:
			require.NoError(t, err)
		}
	})

	scGood := newClientServer(t)
	scBad := newClientServer(t)

	connLoop.Enqueue(&loops.ConnAdd{
		Channel: scGood.serverstream,
		Cancel:  scGood.closeserver,
		Request: &schedulerv1pb.WatchJobsRequestInitial{
			AppId:     "app1",
			Namespace: "ns1",
		},
	})
	connLoop.Enqueue(&loops.ConnAdd{
		Channel: scBad.serverstream,
		Cancel:  scBad.closeserver,
		Request: &schedulerv1pb.WatchJobsRequestInitial{
			AppId:     "app2",
			Namespace: "ns1",
			AcceptJobTypes: []schedulerv1pb.JobTargetType{
				schedulerv1pb.JobTargetType_JOB_TARGET_TYPE_ACTOR_REMINDER,
			},
		},
	})

	// Only the rejected stream is cancelled.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, scBad.serverclosed.Load())
	}, time.Second*5, time.Millisecond*10)

	recvCh := make(chan error, 1)
	go func() {
		_, err := scGood.clientstream.Recv()
		recvCh <- err
	}()

	connLoop.Enqueue(&loops.TriggerRequest{
		ResultFn: func(r api.TriggerResponseResult) {},
		Job: &internalsv1pb.JobEvent{
			Key:  "app||ns1||app1||job1",
			Name: "job1",
			Metadata: &schedulerv1pb.JobMetadata{
				AppId:     "app1",
				Namespace: "ns1",
				Target: &schedulerv1pb.JobTargetMetadata{
					Type: &schedulerv1pb.JobTargetMetadata_Job{
						Job: new(schedulerv1pb.TargetJob),
					},
				},
			},
		},
	})

	select {
	case err := <-recvCh:
		require.NoError(t, err, "live stream was torn down by its sibling's failed add")
	case <-time.After(time.Second * 5):
		t.Fatal("trigger was not delivered: namespace routing lost after failed add")
	}

	require.False(t, scGood.serverclosed.Load(), "live stream closed by failed add")
	require.Nil(t, cancelCalled.Load(), "failed add escalated to pool teardown")

	// A brand new namespace whose only stream fails to add is also tolerated.
	scOnly := newClientServer(t)
	connLoop.Enqueue(&loops.ConnAdd{
		Channel: scOnly.serverstream,
		Cancel:  scOnly.closeserver,
		Request: &schedulerv1pb.WatchJobsRequestInitial{
			AppId:     "app3",
			Namespace: "ns2",
			AcceptJobTypes: []schedulerv1pb.JobTargetType{
				schedulerv1pb.JobTargetType_JOB_TARGET_TYPE_ACTOR_REMINDER,
			},
		},
	})
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, scOnly.serverclosed.Load())
	}, time.Second*5, time.Millisecond*10)

	connLoop.Close(new(loops.Shutdown))
	require.Nil(t, cancelCalled.Load(), "failed add escalated to pool teardown")
}
