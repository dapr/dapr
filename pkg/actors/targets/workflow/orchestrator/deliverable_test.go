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

	"github.com/dapr/durabletask-go/api/protos"
)

func Test_isDeliverableEvent(t *testing.T) {
	for name, ev := range map[string]*protos.HistoryEvent{
		"EventRaised":         {EventType: &protos.HistoryEvent_EventRaised{}},
		"ExecutionTerminated": {EventType: &protos.HistoryEvent_ExecutionTerminated{}},
		"ExecutionSuspended":  {EventType: &protos.HistoryEvent_ExecutionSuspended{}},
		"ExecutionResumed":    {EventType: &protos.HistoryEvent_ExecutionResumed{}},
		"TaskCompleted":       {EventType: &protos.HistoryEvent_TaskCompleted{}},
		"TaskFailed":          {EventType: &protos.HistoryEvent_TaskFailed{}},
		"ChildCompleted":      {EventType: &protos.HistoryEvent_SubOrchestrationInstanceCompleted{}},
		"ChildFailed":         {EventType: &protos.HistoryEvent_SubOrchestrationInstanceFailed{}},
	} {
		assert.True(t, isDeliverableEvent(ev), name)
	}

	for name, ev := range map[string]*protos.HistoryEvent{
		"ExecutionCompleted": {EventType: &protos.HistoryEvent_ExecutionCompleted{}},
		"ExecutionStarted":   {EventType: &protos.HistoryEvent_ExecutionStarted{}},
		"TaskScheduled":      {EventType: &protos.HistoryEvent_TaskScheduled{}},
		"TimerFired":         {EventType: &protos.HistoryEvent_TimerFired{}},
		"ContinueAsNew":      {EventType: &protos.HistoryEvent_ContinueAsNew{}},
		"none":               {},
		"nil":                nil,
	} {
		assert.False(t, isDeliverableEvent(ev), name)
	}
}
