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
// completion, or a timer firing, whose scheduling the durable history does
// not show yet. A turn dispatches its activities and arms its timers before
// it saves, so a completion or firing can reach admission ahead of its own
// TaskScheduled or TimerCreated row: the sender must re-deliver rather than
// have it dropped as unmatched. It crosses the router as a string, so
// callers match it by suffix.
var ErrSchedulingNotDurable = errors.New("the task's scheduling is not yet durable")

// defaultSchedulingDurableWindow bounds how long a completion or firing may
// keep being refused while its scheduling is still committing. It is sized to
// the state commit timeout: past that the save has either landed or failed,
// so a completion or firing still refused is not merely ahead of its row.
const defaultSchedulingDurableWindow = 30 * time.Second

// SchedulingDurableWindow resolves that bound once per process. The env
// override exists for integration tests that cannot wait a real commit
// timeout; it is not a supported production knob.
var SchedulingDurableWindow = sync.OnceValue(func() time.Duration {
	return EnvDurationOr("DAPR_WORKFLOW_TEST_SCHEDULING_DURABLE_WINDOW", defaultSchedulingDurableWindow)
})

// InSchedulingDurableWindow reports whether stamped, the time another host
// stamped on the event it scheduled, is within SchedulingDurableWindow of
// now. It is read against another clock; at this granularity skew is noise,
// and an event carrying no stamp reads as ancient, which is the safe
// direction. Whoever creates the reminder chooses the stamp, though: one far
// in the future would otherwise never leave the window, so one more than the
// window ahead of this clock is as expired as one more than the window
// behind it.
func InSchedulingDurableWindow(stamped time.Time) bool {
	window := SchedulingDurableWindow()
	age := time.Since(stamped)
	return -window < age && age < window
}

// IsSchedulingNotDurable reports whether err is the orchestrator's
// not-yet-durable refusal. It crosses the router as a string, so it matches
// by suffix.
func IsSchedulingNotDurable(err error) bool {
	return err != nil && strings.HasSuffix(err.Error(), ErrSchedulingNotDurable.Error())
}
