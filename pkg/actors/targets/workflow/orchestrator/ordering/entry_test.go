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

package ordering

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/kit/ptr"
)

func TestEntryStartPriority(t *testing.T) {
	s := queued(keyK)
	s.Inbox[0].GetExecutionStarted().Priority = &protos.Priority{PriorityLevel: ptr.Of(protos.PriorityLevel_PRIORITY_LEVEL_HIGH), FairnessWeight: ptr.Of(uint32(5))}

	key, e, err := (&Ordering{ActorID: "i"}).entry(s)
	require.NoError(t, err)
	assert.Equal(t, "k", key)
	assert.Equal(t, "wf", e.WorkflowName)
	assert.Equal(t, protos.PriorityLevel_PRIORITY_LEVEL_HIGH, e.PriorityLevel, "the entry carries what the instance was started with")
	assert.Equal(t, uint32(5), e.FairnessWeight)

	_, e, err = (&Ordering{ActorID: "i"}).entry(queued(keyK))
	require.NoError(t, err)
	assert.Equal(t, protos.PriorityLevel_PRIORITY_LEVEL_UNSPECIFIED, e.PriorityLevel, "an instance started with nothing carries nothing")
	assert.Zero(t, e.FairnessWeight)
}
