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
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/dapr/dapr/pkg/actors/api"
	"github.com/dapr/durabletask-go/backend"
)

// outboxKey is the row holding the history positions of the events this
// workflow sent with SendEvent that the target has not acknowledged yet. It is
// written in the same transaction as the turn that sent them. ContinueAsNew
// replaces the history, so the orchestrator does not continue as new while
// any position is left.
const outboxKey = "send-event-outbox"

// outboxRow is the stored outbox. ExecutionID ties it to one execution: a
// daprd without the outbox does not delete the row when it continues the
// workflow as new, recreates or purges it, and the next execution ignores it.
type outboxRow struct {
	ExecutionID string `json:"executionId"`
	Positions   []int  `json:"positions"`
}

func (s *State) executionID() string {
	return executionStartedOf(s.History, nil).GetWorkflowInstance().GetExecutionId().GetValue()
}

// errOutboxBeyondHistory marks an outbox row that points past the loaded
// history: a read that raced a save, which wrote both rows, so the load is
// retried.
var errOutboxBeyondHistory = errors.New("outbox points past the loaded history")

// Outbox returns the EventSent events not yet acknowledged by their target.
func (s *State) Outbox() []*backend.HistoryEvent {
	events := make([]*backend.HistoryEvent, 0, len(s.outbox))
	for _, p := range s.outbox {
		events = append(events, s.History[p])
	}
	return events
}

// HasOutbox reports whether any sent event is still owed to its target.
func (s *State) HasOutbox() bool {
	return len(s.outbox) > 0
}

// RemoveFromOutbox drops the given sent events, matched on event ID and
// timestamp, once their targets acknowledged or permanently rejected them.
func (s *State) RemoveFromOutbox(sent []*backend.HistoryEvent) {
	kept := s.outbox[:0:0]
	for _, p := range s.outbox {
		if !containsSent(sent, s.History[p]) {
			kept = append(kept, p)
		}
	}
	if len(kept) != len(s.outbox) {
		s.outbox = kept
		s.outboxDirty = true
	}
}

// addToOutbox records the sent event at history position p before the turn
// is saved. The target dedups events by name and timestamp, and two sends can
// read the same clock value, so each send is stamped strictly after the
// previous sent event of the history, delivered or not.
func (s *State) addToOutbox(p int) {
	e := s.History[p]
	for i := p - 1; i >= 0; i-- {
		if s.History[i].GetEventSent() == nil {
			continue
		}
		if last := s.History[i].GetTimestamp().AsTime(); !e.GetTimestamp().AsTime().After(last) {
			e.Timestamp = timestamppb.New(last.Add(time.Nanosecond))
		}
		break
	}
	s.outbox = append(s.outbox, p)
	s.outboxDirty = true
}

// OutboxDirty reports whether the outbox changed since it was loaded or saved.
func (s *State) OutboxDirty() bool {
	return s.outboxDirty
}

func (s *State) outboxSaveOperation() (*api.TransactionalOperation, error) {
	if !s.outboxDirty {
		return nil, nil
	}
	if len(s.outbox) == 0 {
		if !s.outboxPersisted {
			return nil, nil
		}
		return &api.TransactionalOperation{
			Operation: api.Delete,
			Request:   api.TransactionalDelete{Key: outboxKey},
		}, nil
	}
	data, err := json.Marshal(outboxRow{ExecutionID: s.executionID(), Positions: s.outbox})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal outbox: %w", err)
	}
	return &api.TransactionalOperation{
		Operation: api.Upsert,
		Request:   api.TransactionalUpsert{Key: outboxKey, Value: data},
	}, nil
}

// loadOutbox parses the outbox row. A row of another execution is ignored;
// the next send overwrites it and a purge deletes it. Every position must
// point, in increasing order, at an EventSent event of the loaded history.
func (s *State) loadOutbox(data []byte) error {
	var row outboxRow
	if err := json.Unmarshal(data, &row); err != nil {
		return fmt.Errorf("failed to unmarshal outbox: %w", err)
	}
	if row.ExecutionID != s.executionID() {
		return nil
	}
	positions := row.Positions
	for i, p := range positions {
		if p >= len(s.History) {
			return fmt.Errorf("%w: position %d, history length %d", errOutboxBeyondHistory, p, len(s.History))
		}
		if p < 0 || s.History[p].GetEventSent() == nil || (i > 0 && p <= positions[i-1]) {
			return fmt.Errorf("outbox position %d does not point at a sent event", p)
		}
	}
	s.outbox = positions
	s.outboxPersisted = true
	return nil
}

func containsSent(sent []*backend.HistoryEvent, e *backend.HistoryEvent) bool {
	for _, x := range sent {
		if x.GetEventId() == e.GetEventId() && proto.Equal(x.GetTimestamp(), e.GetTimestamp()) {
			return true
		}
	}
	return false
}
