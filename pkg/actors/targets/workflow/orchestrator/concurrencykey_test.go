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

package orchestrator

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	actorapi "github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/fake"
	"github.com/dapr/dapr/pkg/actors/reminders"
	remindersfake "github.com/dapr/dapr/pkg/actors/reminders/fake"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	"github.com/dapr/durabletask-go/api/protos"
)

func Test_timerAndCascadeTerminateConcurrencyKey(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		creates []*actorapi.CreateReminderRequest
	)
	rems := remindersfake.New().
		WithCreate(func(_ context.Context, req *actorapi.CreateReminderRequest) error {
			mu.Lock()
			defer mu.Unlock()
			creates = append(creates, req)
			return nil
		})
	fact, err := New(t.Context(), Options{
		AppID:              "testapp",
		Namespace:          "default",
		WorkflowActorType:  "dapr.internal.default.testapp.workflow",
		ActivityActorType:  "dapr.internal.default.testapp.activity",
		RetentionActorType: "dapr.internal.default.testapp.retention",
		ActorTypeBuilder:   common.NewActorTypeBuilder("default"),
		Actors: fake.New().WithReminders(func(context.Context) (reminders.Interface, error) {
			return rems, nil
		}),
	})
	require.NoError(t, err)
	o := fact.GetOrCreate("parent").(*orchestrator)

	require.NoError(t, o.createTimerReminder(t.Context(), "timer-1", wrapperspb.String("payload"), time.Now(), "orders"))
	require.NoError(t, o.createTimerReminder(t.Context(), "timer-2", wrapperspb.String("payload"), time.Now(), ""))
	require.NoError(t, o.createCascadeTerminateReminder(t.Context(), childRef{instanceID: "child-1", name: "payments"}, &protos.ExecutionTerminatedEvent{}))
	require.NoError(t, o.createCascadeTerminateReminder(t.Context(), childRef{instanceID: "child-2"}, &protos.ExecutionTerminatedEvent{}))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, creates, 4)
	assert.Equal(t, new("orders"), creates[0].ConcurrencyKey, "a timer counts toward its workflow's limit")
	assert.Nil(t, creates[1].ConcurrencyKey)
	assert.Equal(t, new("payments"), creates[2].ConcurrencyKey, "a cascade terminate counts toward the child's limit")
	assert.Nil(t, creates[3].ConcurrencyKey)
	for _, req := range creates {
		assert.False(t, req.Pull, "workflow turns are not pulled")
	}
}
