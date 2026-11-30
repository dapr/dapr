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

package connections

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schedulerv1pb "github.com/dapr/dapr/pkg/proto/scheduler/v1"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops"
	"github.com/dapr/dapr/pkg/scheduler/server/internal/pool/loops/connections/store"
	"github.com/dapr/kit/events/loop"
	"github.com/dapr/kit/ptr"
)

func TestGetStreamLoopActorRouting(t *testing.T) {
	t.Parallel()

	newConns := func(placementEnabled bool) *connections {
		pool := store.New()
		for _, addr := range []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3"} {
			pool.Add(store.Options{
				ActorTypes:   []string{"mytype"},
				ActorAddress: ptr.Of(addr),
				Loop:         loop.New[loops.EventStream](1).NewLoop(nil),
			})
		}
		return &connections{streamPool: pool, placementEnabled: placementEnabled}
	}

	meta := &schedulerv1pb.JobMetadata{
		Target: &schedulerv1pb.JobTargetMetadata{
			Type: &schedulerv1pb.JobTargetMetadata_Actor{
				Actor: &schedulerv1pb.TargetActorReminder{Type: "mytype", Id: "myid"},
			},
		},
	}

	t.Run("an actor's triggers all route to its owner host", func(t *testing.T) {
		c := newConns(true)
		first, ok := c.getStreamLoop(meta)
		require.True(t, ok)
		for range 10 {
			l, lok := c.getStreamLoop(meta)
			require.True(t, lok)
			assert.Same(t, first, l)
		}
	})

	t.Run("without placement served here triggers round robin", func(t *testing.T) {
		c := newConns(false)
		seen := make(map[loop.Interface[loops.EventStream]]struct{})
		for range 9 {
			l, lok := c.getStreamLoop(meta)
			require.True(t, lok)
			seen[l] = struct{}{}
		}
		assert.Len(t, seen, 3)
	})
}

func TestActorOwner(t *testing.T) {
	t.Parallel()

	newConns := func(placementEnabled bool, served func() bool) *connections {
		pool := store.New()
		for _, addr := range []string{"127.0.0.1:1", "127.0.0.1:2"} {
			pool.Add(store.Options{
				ActorTypes:   []string{"mytype"},
				ActorAddress: ptr.Of(addr),
				Loop:         loop.New[loops.EventStream](1).NewLoop(nil),
			})
		}
		return &connections{streamPool: pool, placementEnabled: placementEnabled, placementServed: served}
	}
	served := func(v bool) func() bool { return func() bool { return v } }

	t.Run("known while sidecars take placement from the schedulers", func(t *testing.T) {
		t.Parallel()
		addr, ok := newConns(true, served(true)).actorOwner("mytype", "myid")
		require.True(t, ok)
		assert.Contains(t, []string{"127.0.0.1:1", "127.0.0.1:2"}, addr)
	})

	t.Run("unknown when this scheduler does not serve placement", func(t *testing.T) {
		t.Parallel()
		_, ok := newConns(false, served(true)).actorOwner("mytype", "myid")
		assert.False(t, ok)
	})

	t.Run("unknown while sidecars use a placement service or no leader is advertised", func(t *testing.T) {
		t.Parallel()
		_, ok := newConns(true, served(false)).actorOwner("mytype", "myid")
		assert.False(t, ok)
	})

	t.Run("unknown without a served check", func(t *testing.T) {
		t.Parallel()
		_, ok := newConns(true, nil).actorOwner("mytype", "myid")
		assert.False(t, ok)
	})
}
