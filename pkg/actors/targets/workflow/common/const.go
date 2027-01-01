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

package common

import (
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	ReminderPrefixActivityResult = "activity-result-"
)

// ActivityResultReminderName returns the name of an activity-result reminder:
// the prefix, a unique part, and the execution ID of the workflow generation
// that dispatched the activity when it is known. The name carries the
// execution ID rather than the data, so a daprd that predates it still reads
// the reminder: it matches on the prefix and decodes the data as before. The
// unique part must not contain a dot.
func ActivityResultReminderName(unique, parentExecutionID string) string {
	if parentExecutionID == "" {
		return ReminderPrefixActivityResult + unique
	}
	return ReminderPrefixActivityResult + unique + "." + parentExecutionID
}

// ActivityResultParentExecutionID returns the execution ID an
// activity-result reminder name carries, or "" when it carries none.
func ActivityResultParentExecutionID(name string) string {
	_, id, _ := strings.Cut(strings.TrimPrefix(name, ReminderPrefixActivityResult), ".")
	return id
}

// ErrSchedulingNotDurable is the orchestrator's refusal of an activity
// completion whose scheduling the durable history does not show yet. A turn
// dispatches its activities before it saves, so a completion can reach
// admission ahead of its own TaskScheduled row: the sender must re-deliver
// rather than have the result dropped as unmatched. It crosses the router as
// a string, so callers match it by suffix.
var ErrSchedulingNotDurable = errors.New("the task's scheduling is not yet durable")

// ErrResultForOtherExecution is the orchestrator's refusal of an activity
// result dispatched under an execution other than the one it stores: a
// straggler from an earlier generation, or the result of a ContinueAsNew
// generation whose turn did not save. The activity actor must not keep the
// call's success: the turn that runs again dispatches the task under the same
// TaskExecutionId, and it must run again rather than follow the cached call.
// It crosses the router as a string, so callers match it by suffix.
var ErrResultForOtherExecution = errors.New("the activity result was dispatched under another execution of the workflow")

// DefaultInflightCacheTTL is how long an activity actor keeps the cached
// outcome of a finished activity: retries that arrive in that time follow it
// rather than run the activity again. For a result that went into a reminder,
// the time counts from the result's timestamp.
const DefaultInflightCacheTTL = 60 * time.Second

// InflightCacheTTL resolves that time once per process. The env override
// exists for integration tests that cannot wait a minute; it is not a
// supported production knob.
var InflightCacheTTL = sync.OnceValue(func() time.Duration {
	return EnvDurationOr("DAPR_WORKFLOW_TEST_INFLIGHT_CACHE_TTL", DefaultInflightCacheTTL)
})

// IsResultForOtherExecution reports whether err is the orchestrator's refusal
// of an activity result dispatched under another execution.
func IsResultForOtherExecution(err error) bool {
	return err != nil && strings.HasSuffix(err.Error(), ErrResultForOtherExecution.Error())
}

// defaultSchedulingDurableWindow bounds how long a completion may keep being
// refused while its scheduling is still committing. It is sized to the state
// commit timeout: past that the save has either landed or failed. A result in
// a reminder is refused for InflightCacheTTL longer, as a turn that runs again
// may still save its scheduling.
const defaultSchedulingDurableWindow = 30 * time.Second

// SchedulingDurableWindow resolves that bound once per process. The env
// override exists for integration tests that cannot wait a real commit
// timeout; it is not a supported production knob.
var SchedulingDurableWindow = sync.OnceValue(func() time.Duration {
	return EnvDurationOr("DAPR_WORKFLOW_TEST_SCHEDULING_DURABLE_WINDOW", defaultSchedulingDurableWindow)
})

// IsSchedulingNotDurable reports whether err is the orchestrator's
// not-yet-durable refusal. It crosses the router as a string, so it matches
// by suffix.
func IsSchedulingNotDurable(err error) bool {
	return err != nil && strings.HasSuffix(err.Error(), ErrSchedulingNotDurable.Error())
}
