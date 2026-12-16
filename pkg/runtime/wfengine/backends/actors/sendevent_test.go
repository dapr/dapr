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

package actors

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/dapr/durabletask-go/api/protos"
)

func TestSendsAndContinuesAsNew(t *testing.T) {
	send := &protos.WorkflowAction{WorkflowActionType: &protos.WorkflowAction_SendEvent{SendEvent: &protos.SendEventAction{}}}
	complete := func(status protos.OrchestrationStatus) *protos.WorkflowAction {
		return &protos.WorkflowAction{WorkflowActionType: &protos.WorkflowAction_CompleteWorkflow{CompleteWorkflow: &protos.CompleteWorkflowAction{WorkflowStatus: status}}}
	}
	can := complete(protos.OrchestrationStatus_ORCHESTRATION_STATUS_CONTINUED_AS_NEW)

	assert.True(t, sendsAndContinuesAsNew([]*protos.WorkflowAction{send, can}))
	assert.False(t, sendsAndContinuesAsNew([]*protos.WorkflowAction{send}))
	assert.False(t, sendsAndContinuesAsNew([]*protos.WorkflowAction{can}))
	assert.False(t, sendsAndContinuesAsNew([]*protos.WorkflowAction{send, complete(protos.OrchestrationStatus_ORCHESTRATION_STATUS_COMPLETED)}))
}
