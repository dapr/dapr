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

package state

import (
	"encoding/json"
	"time"

	"github.com/dapr/durabletask-go/backend"
)

// retentionKey is the row holding the retention decision made when the
// instance's run completed.
const retentionKey = "retention"

// retentionRow is the persisted retention decision of one completed run. It
// names the run it was made for, by execution ID and completion time, so a
// row an older binary's purge or ID reuse left behind is not applied to a
// later run. Exactly one of Deadline and Keep is set.
type retentionRow struct {
	ExecutionID string     `json:"executionId"`
	CompletedAt time.Time  `json:"completedAt"`
	Deadline    *time.Time `json:"deadline,omitempty"`
	Keep        bool       `json:"keep,omitempty"`
}

func (r *retentionRow) valid() bool {
	return !r.CompletedAt.IsZero() && (r.Deadline != nil) != r.Keep
}

// completedEvent is the run's final ExecutionCompleted event, nil while the
// run has not completed.
func (s *State) completedEvent() *backend.HistoryEvent {
	if !s.IsCompleted() {
		return nil
	}
	return s.History[len(s.History)-1]
}

func (s *State) executionID() string {
	return executionStartedOf(s.History, s.Inbox).GetWorkflowInstance().GetExecutionId().GetValue()
}

// CommitsCompletion reports whether the next save writes the run's
// ExecutionCompleted event.
func (s *State) CommitsCompletion() bool {
	return s.historyAddedCount > 0 && s.IsCompleted()
}

// SetRetention records the completed run's retention decision: the time its
// state is purged, or nil to keep it. The next save writes it.
func (s *State) SetRetention(deadline *time.Time) {
	completed := s.completedEvent()
	if completed == nil {
		return
	}
	row := &retentionRow{
		ExecutionID: s.executionID(),
		CompletedAt: completed.GetTimestamp().AsTime(),
		Keep:        deadline == nil,
	}
	if deadline != nil {
		d := deadline.UTC()
		row.Deadline = &d
	}
	s.retention = row
	s.retentionChanged = true
}

// RetentionDeadline returns the retention decision recorded when the run the
// state holds completed: the time its state is purged, or nil when it is
// kept. ok is false when no decision was recorded for this run, as for a run
// an older binary completed.
func (s *State) RetentionDeadline() (deadline *time.Time, ok bool) {
	r := s.retention
	completed := s.completedEvent()
	if r == nil || completed == nil ||
		r.ExecutionID != s.executionID() ||
		!r.CompletedAt.Equal(completed.GetTimestamp().AsTime()) {
		return nil, false
	}
	return r.Deadline, true
}

// clearRetention drops the decision; the next save deletes the row.
func (s *State) clearRetention() {
	if s.retention != nil || s.retentionPersisted {
		s.retention = nil
		s.retentionChanged = true
	}
}

func (s *State) loadRetention(actorID string, data []byte) {
	s.retentionPersisted = true
	var row retentionRow
	if err := json.Unmarshal(data, &row); err != nil || !row.valid() {
		// Not a format this binary writes: the policy applies, as for a
		// run with no decision, and a purge still deletes the row.
		wfLogger.Debugf("%s: ignoring unreadable retention row: %q", actorID, data)
		return
	}
	s.retention = &row
}
