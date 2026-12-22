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

package dissemination

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1pb "github.com/dapr/dapr/pkg/proto/placement/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(closebacklog))
}

// closebacklog verifies that tearing down a namespace's disseminator, which
// has to drain whatever its streams left queued, does not block the
// namespaces loop and with it every other namespace.
type closebacklog struct {
	place *placement.Placement
}

func (c *closebacklog) Setup(t *testing.T) []framework.Option {
	c.place = placement.New(t)

	return []framework.Option{
		framework.WithProcesses(c.place),
	}
}

func (c *closebacklog) Run(t *testing.T, ctx context.Context) {
	c.place.WaitUntilRunning(t, ctx)

	assert.Eventually(t, func() bool {
		return c.place.IsLeader(t, ctx)
	}, time.Second*10, time.Millisecond*10)

	client := c.place.Client(t, ctx)

	// A host with many actor types makes namespace "a"'s table, and with it
	// the cost of every table push, large.
	entities := make([]string, 500)
	for i := range entities {
		entities[i] = "actor" + strconv.Itoa(i)
	}
	hostA := &v1pb.Host{
		Name: "a", Port: 1001, Entities: entities,
		Id: "a", Namespace: "a",
	}

	actx, acancel := context.WithCancel(ctx)
	a, err := client.ReportDaprStatus(actx)
	require.NoError(t, err)
	require.NoError(t, a.Send(hostA))
	closebacklogAck(t, a, hostA)

	// A second stream of namespace "a" without actor types: every REPORT on
	// it is answered with a one-shot push of the namespace's table, so the
	// disseminator of "a" is left with a queue that takes seconds to work
	// through. The stream is cancelled so the pushes fail straight away.
	bctx, bcancel := context.WithCancel(ctx)
	burst, err := client.ReportDaprStatus(bctx)
	require.NoError(t, err)
	report := &v1pb.Host{Id: "a", Namespace: "a", Operation: v1pb.HostOperation_REPORT}
	for range 50000 {
		require.NoError(t, burst.Send(report))
	}
	bcancel()

	// Closing the last stream of namespace "a" shuts its disseminator down.
	acancel()

	// A host of another namespace must still be served promptly. While the
	// namespaces loop is blocked on the teardown, the acks of this stream are
	// not delivered either and its round ends in a dissemination timeout.
	hostB := &v1pb.Host{
		Name: "b", Port: 1002, Entities: []string{"actorB"},
		Id: "b", Namespace: "b",
	}
	start := time.Now()
	b, err := client.ReportDaprStatus(ctx)
	require.NoError(t, err)
	require.NoError(t, b.Send(hostB))
	closebacklogAck(t, b, hostB)
	assert.Less(t, time.Since(start), time.Second*3,
		"joining namespace b waited for the teardown of namespace a")
}

// closebacklogAck acknowledges one full dissemination round on the stream.
func closebacklogAck(t *testing.T, s v1pb.Placement_ReportDaprStatusClient, host *v1pb.Host) {
	t.Helper()

	for _, op := range []string{"lock", "update", "unlock"} {
		r, err := s.Recv()
		require.NoError(t, err, "dissemination round of namespace %s did not complete", host.GetNamespace())
		require.Equal(t, op, r.GetOperation())
		require.NoError(t, s.Send(host))
	}
}
