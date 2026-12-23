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

package quorum

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/placement"
	"github.com/dapr/dapr/tests/integration/framework/process/ports"
	"github.com/dapr/dapr/tests/integration/framework/process/sentry"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(idleraft))
}

// idleraft verifies that with mTLS a placement closes a connection to its
// raft port which never starts the TLS handshake, while the handshakes of its
// peers still pass and the cluster keeps a leader.
type idleraft struct {
	sentry    *sentry.Sentry
	places    []*placement.Placement
	raftPorts []int
}

func (i *idleraft) Setup(t *testing.T) []framework.Option {
	i.sentry = sentry.New(t)

	fp := ports.Reserve(t, 3)
	i.raftPorts = []int{fp.Port(t), fp.Port(t), fp.Port(t)}
	opts := []placement.Option{
		placement.WithInitialCluster(fmt.Sprintf("p1=localhost:%d,p2=localhost:%d,p3=localhost:%d",
			i.raftPorts[0], i.raftPorts[1], i.raftPorts[2])),
		placement.WithInitialClusterPorts(i.raftPorts...),
		placement.WithSentry(t, i.sentry),
	}
	i.places = []*placement.Placement{
		placement.New(t, append(opts, placement.WithID("p1"))...),
		placement.New(t, append(opts, placement.WithID("p2"))...),
		placement.New(t, append(opts, placement.WithID("p3"))...),
	}

	return []framework.Option{
		framework.WithProcesses(i.sentry, fp, i.places[0], i.places[1], i.places[2]),
	}
}

func (i *idleraft) Run(t *testing.T, ctx context.Context) {
	i.sentry.WaitUntilRunning(t, ctx)
	for _, p := range i.places {
		p.WaitUntilRunning(t, ctx)
	}

	hasLeader := func() {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var leaders int
			for _, p := range i.places {
				if p.IsLeader(t, ctx) {
					leaders++
				}
			}
			assert.Equal(c, 1, leaders)
		}, time.Second*20, time.Millisecond*50)
	}
	hasLeader()

	// TCP only, nothing is ever sent. The server ends the handshake after 10
	// seconds, so reading returns EOF well before the deadline. Without the
	// handshake timeout the connection stays open and the read times out.
	errCh := make(chan error, len(i.raftPorts))
	for _, port := range i.raftPorts {
		conn, err := net.Dial("tcp", "localhost:"+strconv.Itoa(port))
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second*25)))
		go func() {
			_, rerr := conn.Read(make([]byte, 1))
			errCh <- rerr
		}()
	}
	for range i.raftPorts {
		require.ErrorIs(t, <-errCh, io.EOF)
	}

	hasLeader()
}
