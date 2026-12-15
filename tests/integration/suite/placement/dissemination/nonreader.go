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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	v1pb "github.com/dapr/dapr/pkg/proto/placement/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(nonreader))
}

// nonreader verifies that closing the stream of a member which stopped
// reading does not hang placement. The member's table is larger than its
// flow-control window, so placement's send of the order behind it parks.
// When the member then half-closes, placement must abort that send to tear
// the stream down, and keep serving other namespaces.
type nonreader struct {
	place *placement.Placement
}

func (n *nonreader) Setup(t *testing.T) []framework.Option {
	n.place = placement.New(t)

	return []framework.Option{
		framework.WithProcesses(n.place),
	}
}

func (n *nonreader) Run(t *testing.T, ctx context.Context) {
	n.place.WaitUntilRunning(t, ctx)

	assert.Eventually(t, func() bool {
		return n.place.IsLeader(t, ctx)
	}, time.Second*10, time.Millisecond*10)

	// A fixed window, which is only reopened when the client reads.
	conn, err := grpc.NewClient(n.place.Address(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithStaticStreamWindowSize(65535),
	)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	// The table lists every type under every type: about 500KiB.
	entities := make([]string, 100)
	for i := range entities {
		entities[i] = fmt.Sprintf("actor-%03d-%s", i, strings.Repeat("x", 40))
	}
	stuckHost := &v1pb.Host{
		Name: "stuck", Port: 1001, Entities: entities,
		Id: "stuck", Namespace: "stuck",
	}

	stuck, err := v1pb.NewPlacementClient(conn).ReportDaprStatus(ctx)
	require.NoError(t, err)
	require.NoError(t, stuck.Send(stuckHost))
	order, err := stuck.Recv()
	require.NoError(t, err)
	require.Equal(t, "lock", order.GetOperation())

	// The lock ack makes placement send the table, which is never read. The
	// update ack makes it send the unlock, which cannot be written behind
	// the table. The half-close then makes placement close the stream.
	for _, op := range []v1pb.HostOperation{v1pb.HostOperation_LOCK, v1pb.HostOperation_UPDATE} {
		stuckHost.Operation = op
		require.NoError(t, stuck.Send(stuckHost))
	}
	require.NoError(t, stuck.CloseSend())

	otherHost := &v1pb.Host{
		Name: "other", Port: 1002, Entities: []string{"myactor"},
		Id: "other", Namespace: "other",
	}
	other, err := n.place.Client(t, ctx).ReportDaprStatus(ctx)
	require.NoError(t, err)
	require.NoError(t, other.Send(otherHost))

	errCh := make(chan error, 1)
	go func() {
		for _, op := range []string{"lock", "update", "unlock"} {
			order, err := other.Recv()
			if err == nil && order.GetOperation() != op {
				err = fmt.Errorf("expected %s, got %s", op, order.GetOperation())
			}
			if err == nil {
				err = other.Send(otherHost)
			}
			if err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(time.Second * 10):
		require.Fail(t, "placement did not disseminate to another namespace after closing a stream which does not read")
	}
}
