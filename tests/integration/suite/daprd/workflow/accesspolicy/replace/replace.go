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

package replace

import (
	"time"

	"github.com/dapr/durabletask-go/task"
)

const (
	resultCheckFailed = "check failed"
	resultChecked     = "checked"
	resultApproved    = "APPROVED"
	resultPaid        = "paid"
)

// orderWorkflow calls Check, on the app checkAppID names when given, and
// after a failed Check keeps the instance running until a "continue" event.
func orderWorkflow(checkAppID func() string) func(*task.WorkflowContext) (any, error) {
	return func(ctx *task.WorkflowContext) (any, error) {
		var opts []task.ChildWorkflowOption
		if checkAppID != nil {
			opts = append(opts, task.WithChildWorkflowAppID(checkAppID()))
		}
		if err := ctx.CallChildWorkflow("Check", opts...).Await(nil); err != nil {
			_ = ctx.WaitForSingleEvent("continue", time.Hour).Await(nil)
			return resultCheckFailed, nil //nolint:nilerr
		}
		return resultChecked, nil
	}
}

func checkWorkflow(*task.WorkflowContext) (any, error) {
	return resultApproved, nil
}

// paymentWorkflow keeps the instance running until a "settle" event.
func paymentWorkflow(ctx *task.WorkflowContext) (any, error) {
	_ = ctx.WaitForSingleEvent("settle", time.Hour).Await(nil)
	return resultPaid, nil
}
