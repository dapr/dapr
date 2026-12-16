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

package executor

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/executor/pending"
)

// Test_haltNonHostedReportsMovedWaiters covers a waiter that registered in
// this host's pending map while its key was local. When a rebalance moves
// the key, the waiter must be told, even though no executor actor for the
// key is in this host's table.
func Test_haltNonHostedReportsMovedWaiters(t *testing.T) {
	t.Parallel()

	p := pending.New()
	f := newHaltTestFactory(t, p)

	moved := map[string]int{}
	for _, k := range []struct{ taskType, key string }{
		{TaskTypeActivity, "wf::1::0"},
		{TaskTypeActivity, "wf::2::0"},
		{TaskTypeWorkflow, "wf|with|bars"},
	} {
		pk := PendingKey(k.taskType, k.key)
		dereg := p.RegisterMovable(pk, func(pending.Result) {}, func() { moved[pk]++ })
		t.Cleanup(dereg)
	}

	var looked []string
	require.NoError(t, f.HaltNonHosted(t.Context(), func(req *api.LookupActorRequest) bool {
		assert.Equal(t, haltTestActorType, req.ActorType)
		looked = append(looked, req.ActorID)
		return req.ActorID == "wf::2::0"
	}))

	assert.ElementsMatch(t, []string{"wf::1::0", "wf::2::0", "wf|with|bars"}, looked,
		"each waiter's executor actor ID must be looked up, task type removed")
	assert.Equal(t, map[string]int{
		PendingKey(TaskTypeActivity, "wf::1::0"):     1,
		PendingKey(TaskTypeWorkflow, "wf|with|bars"): 1,
	}, moved)
}
