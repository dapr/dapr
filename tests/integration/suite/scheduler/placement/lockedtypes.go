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

package placement

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/scheduler"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(lockedtypes))
}

// lockedtypes asserts how actor types changed during an unacknowledged
// dissemination round are handled: a type the round does not hold is
// disseminated right away in a round of its own, and a type it holds is
// disseminated again once the round completes.
type lockedtypes struct {
	sched *scheduler.Scheduler
}

func (l *lockedtypes) Setup(t *testing.T) []framework.Option {
	l.sched = scheduler.New(t,
		scheduler.WithPlacementEnabled(true),
		// The first round stays unacknowledged while the second runs.
		scheduler.WithPlacementDisseminateTimeout(time.Second*30),
	)
	return []framework.Option{
		framework.WithProcesses(l.sched),
	}
}

func (l *lockedtypes) Run(t *testing.T, ctx context.Context) {
	l.sched.WaitUntilRunning(t, ctx)

	l.sched.WatchJobsSuccess(t, ctx, &schedulerv1pb.WatchJobsRequestInitial{
		AppId:                      "capable-sidecar",
		Namespace:                  "default",
		SupportsSchedulerPlacement: true,
	})

	// Host A's goroutine and the test both send on stream A.
	var sendLock sync.Mutex
	sendAck := func(stream schedulerv1pb.Scheduler_ReportActorTypesClient, order *schedulerv1pb.PlacementOrder) error {
		sendLock.Lock()
		defer sendLock.Unlock()
		return stream.Send(&schedulerv1pb.ReportActorTypesRequest{
			Msg: &schedulerv1pb.ReportActorTypesRequest_Ack{Ack: &schedulerv1pb.PlacementOrderAck{
				Operation: order.GetOperation(),
				Seq:       order.GetSeq(),
			}},
		})
	}

	// ackAll acknowledges every order on the stream and forwards the updates
	// of dissemination rounds. The snapshot pushed to a joining stream names
	// no actor types.
	errCh := make(chan error, 2)
	ackAll := func(stream schedulerv1pb.Scheduler_ReportActorTypesClient) <-chan *schedulerv1pb.PlacementOrder {
		updates := make(chan *schedulerv1pb.PlacementOrder, 16)
		go func() {
			for {
				order, err := stream.Recv()
				if err == nil {
					err = sendAck(stream, order)
				}
				if err != nil {
					errCh <- err
					return
				}
				if order.GetOperation() == schedulerv1pb.Operation_OPERATION_UPDATE && len(order.GetActorTypes()) > 0 {
					updates <- order
				}
			}
		}()
		return updates
	}

	nextUpdate := func(updates <-chan *schedulerv1pb.PlacementOrder) map[string]*schedulerv1pb.PlacementTable {
		select {
		case order := <-updates:
			return order.GetTables().GetEntries()
		case err := <-errCh:
			require.NoError(t, err, "placement stream closed")
		case <-time.After(time.Second * 10):
			require.Fail(t, "timed out waiting for a placement update")
		}
		return nil
	}

	// Host A joins and leaves the LOCK of its join round unacknowledged, so
	// that round keeps typeA locked.
	var streamA schedulerv1pb.Scheduler_ReportActorTypesClient
	var lockA *schedulerv1pb.PlacementOrder
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		streamA, err = l.sched.Client(t, ctx).ReportActorTypes(ctx)
		if !assert.NoError(c, err) {
			return
		}
		err = streamA.Send(&schedulerv1pb.ReportActorTypesRequest{
			Msg: &schedulerv1pb.ReportActorTypesRequest_Report{Report: &schedulerv1pb.ActorHost{
				Address:    "127.0.0.1:40001",
				AppId:      "app-a",
				Namespace:  "default",
				ActorTypes: []string{"typeA"},
			}},
		})
		if !assert.NoError(c, err) {
			return
		}
		for {
			lockA, err = streamA.Recv()
			if !assert.NoError(c, err) {
				return
			}
			if len(lockA.GetActorTypes()) > 0 {
				break
			}
			if !assert.NoError(c, sendAck(streamA, lockA)) {
				return
			}
		}
		assert.Equal(c, schedulerv1pb.Operation_OPERATION_LOCK, lockA.GetOperation())
		assert.Equal(c, []string{"typeA"}, lockA.GetActorTypes())
	}, time.Second*20, time.Millisecond*100)
	updatesA := ackAll(streamA)

	// Host B joins with typeA and typeB. Only typeB is free, and it must not
	// wait for the round holding typeA.
	streamB, err := l.sched.Client(t, ctx).ReportActorTypes(ctx)
	require.NoError(t, err)
	require.NoError(t, streamB.Send(&schedulerv1pb.ReportActorTypesRequest{
		Msg: &schedulerv1pb.ReportActorTypesRequest_Report{Report: &schedulerv1pb.ActorHost{
			Address:    "127.0.0.1:40002",
			AppId:      "app-b",
			Namespace:  "default",
			ActorTypes: []string{"typeA", "typeB"},
		}},
	}))
	updatesB := ackAll(streamB)

	for _, updates := range []<-chan *schedulerv1pb.PlacementOrder{updatesA, updatesB} {
		tables := nextUpdate(updates)
		require.Len(t, tables, 1)
		require.Len(t, tables["typeB"].GetHosts(), 1)
	}

	// Releasing typeA must start the follow-up round which brings typeA to
	// host B, which joined after the first round fixed its members.
	require.NoError(t, sendAck(streamA, lockA))

	tables := nextUpdate(updatesB)
	require.Len(t, tables, 1)
	require.Len(t, tables["typeA"].GetHosts(), 2)
}
