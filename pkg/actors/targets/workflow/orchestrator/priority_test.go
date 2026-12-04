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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/pkg/config"
	"github.com/dapr/durabletask-go/api/protos"
)

const (
	levelLow      = protos.PriorityLevel_PRIORITY_LEVEL_LOW
	levelCritical = protos.PriorityLevel_PRIORITY_LEVEL_CRITICAL
)

func TestChildStartPriority(t *testing.T) {
	t.Parallel()

	started := &protos.ExecutionStartedEvent{
		Name:     "parent",
		Priority: &protos.Priority{PriorityLevel: levelLow.Enum(), FairnessWeight: new(uint32(4))},
	}

	o := &orchestrator{factory: &factory{}}
	got := o.childStartPriority(started)
	assert.Equal(t, levelLow, got.GetPriorityLevel(), "no resolver: the parent's start value")
	assert.Equal(t, uint32(4), got.GetFairnessWeight())
	assert.NotSame(t, started.GetPriority(), got, "a copy, not the parent's")
	assert.Nil(t, o.childStartPriority(&protos.ExecutionStartedEvent{Name: "other"}), "no resolver and no start value")

	spec := &config.WorkflowSpec{Priority: &config.WorkflowPriority{
		Default:   &config.PriorityValues{PriorityLevel: new(config.PriorityLevelHigh), FairnessWeight: new(uint32(2))},
		Workflows: []config.NamedPriorityValues{{Name: new("parent"), PriorityLevel: new(config.PriorityLevelCritical)}},
	}}
	o = &orchestrator{factory: &factory{workflowSentPriority: spec.WorkflowSentPriority}}

	got = o.childStartPriority(started)
	require.NotNil(t, got)
	assert.Equal(t, levelCritical, got.GetPriorityLevel(), "the parent's entry")
	assert.Equal(t, uint32(4), got.GetFairnessWeight(), "the parent's start weight")
	assert.NotSame(t, started.GetPriority(), got, "a new message, not the parent's")

	assert.Nil(t, o.childStartPriority(&protos.ExecutionStartedEvent{Name: "other"}), "the parent's default is not passed on")
	got = o.childStartPriority(&protos.ExecutionStartedEvent{Name: "other", Priority: &protos.Priority{PriorityLevel: levelLow.Enum()}})
	assert.Equal(t, levelLow, got.GetPriorityLevel(), "the parent's start level")
	assert.Nil(t, got.FairnessWeight, "no weight from the parent's default")

	o = &orchestrator{factory: &factory{workflowSentPriority: (*config.WorkflowSpec)(nil).WorkflowSentPriority}}
	assert.Nil(t, o.childStartPriority(&protos.ExecutionStartedEvent{Name: "other"}), "nothing resolved: nothing sent")
}

func TestPriorityOf(t *testing.T) {
	t.Parallel()

	assert.Nil(t, priorityOf("", 0))
	got := priorityOf(config.PriorityLevelLow, 0)
	assert.Equal(t, levelLow, got.GetPriorityLevel())
	assert.Nil(t, got.FairnessWeight)
	got = priorityOf("", 9)
	assert.Nil(t, got.PriorityLevel)
	assert.Equal(t, uint32(9), got.GetFairnessWeight())
}
