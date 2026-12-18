/*
Copyright 2024 The Dapr Authors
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

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	timeutils "github.com/dapr/kit/time"
)

// Reminder represents a reminder or timer for a unique actor.
//
//nolint:recvcheck
type Reminder struct {
	ActorID        string         `json:"actorID,omitempty"`
	ActorType      string         `json:"actorType,omitempty"`
	Name           string         `json:"name,omitempty"`
	Data           *anypb.Any     `json:"data,omitempty"`
	Period         ReminderPeriod `json:"period,omitzero"`
	RegisteredTime time.Time      `json:"registeredTime,omitzero"`
	DueTime        string         `json:"dueTime,omitempty"` // Exact input value from user
	ExpirationTime time.Time      `json:"expirationTime,omitzero"`
	Callback       string         `json:"callback,omitempty"` // Used by timers only
	IsTimer        bool           `json:"-"`
	IsRemote       bool           `json:"-"`
	SkipLock       bool           `json:"-"`
	// ExecuteLocally invokes the reminder on this host's actor table without a
	// placement lookup. Set for pull-dispatched deliveries, where the scheduler
	// has already chosen this host by its granted slots and the placement owner
	// is irrelevant.
	ExecuteLocally bool `json:"-"`
	// PullSlot takes the activity slot this host holds for a granted pull
	// delivery. It returns true once, to the work item that runs the
	// activity. Nil when the delivery holds no slot.
	PullSlot func() bool `json:"-"`
	// SkipRetries opts this call out of the router's built-in
	// actor-not-found retry wrapper (constant 1s backoff): a transient
	// resolution failure surfaces to the caller immediately. For callers
	// that own their recovery (e.g. the local wake drive, which escalates a
	// failed drive to a durable reminder), the blind retries only add
	// second-scale tail latency. Unlike SkipLock it does not affect the
	// placement claim or target locking.
	SkipRetries bool `json:"-"`
	// SourceAppID is the app that created the reminder, as verified by the
	// Scheduler against the creator's identity when the job was scheduled.
	// Empty when unknown (state store reminders, timers, older Schedulers).
	SourceAppID string `json:"-"`
	// Removed is cancelled when the timer is deleted or replaced.
	Removed context.Context `json:"-"`
}

// UntilRemoved merges Removed into ctx until removed is called.
func (r *Reminder) UntilRemoved(ctx context.Context) (wctx context.Context, removed func() bool, cancel context.CancelFunc) {
	if r.Removed == nil {
		return ctx, func() bool { return false }, func() {}
	}
	wctx, cancel = context.WithCancel(ctx)
	stop := context.AfterFunc(r.Removed, cancel)
	return wctx, func() bool { return !stop() }, cancel
}

// ActorKey returns the key of the actor for this reminder.
func (r Reminder) ActorKey() string {
	return r.ActorType + DaprSeparator + r.ActorID
}

// Key returns the key for this unique reminder.
func (r Reminder) Key() string {
	return r.ActorType + DaprSeparator + r.ActorID + DaprSeparator + r.Name
}

// NextTick returns the time the reminder should tick again next.
// If the reminder has a TTL and the next tick is beyond the TTL, the second returned value will be false.
func (r Reminder) NextTick() (time.Time, bool) {
	active := r.ExpirationTime.IsZero() || r.RegisteredTime.Before(r.ExpirationTime)
	return r.RegisteredTime, active
}

// HasRepeats returns true if the reminder has repeats left.
func (r Reminder) HasRepeats() bool {
	return r.Period.HasRepeats()
}

// RepeatsLeft returns the number of repeats left.
func (r Reminder) RepeatsLeft() int {
	return r.Period.repeats
}

// TickExecuted should be called after a reminder has been executed.
// "done" will be true if the reminder is done, i.e. no more executions should happen.
// If the reminder is not done, call "NextTick" to get the time it should tick next.
// Note: this method is not concurrency-safe.
func (r *Reminder) TickExecuted() (done bool) {
	if r.Period.repeats > 0 {
		r.Period.repeats--
	}

	if !r.HasRepeats() {
		return true
	}

	r.RegisteredTime = r.Period.GetFollowing(r.RegisteredTime)

	return false
}

// UpdateFromTrack updates the reminder with data from the track object.
func (r *Reminder) UpdateFromTrack(track *ReminderTrack) {
	if track == nil || track.LastFiredTime.IsZero() {
		return
	}

	r.Period.repeats = track.RepetitionLeft
	r.RegisteredTime = r.Period.GetFollowing(track.LastFiredTime)
}

// ScheduledTime returns the time the reminder is scheduled to be executed at.
// This is implemented to comply with the queueable interface.
func (r Reminder) ScheduledTime() time.Time {
	return r.RegisteredTime
}

func (r *Reminder) MarshalJSON() ([]byte, error) {
	type reminderAlias Reminder

	// Custom serializer that encodes times (RegisteredTime and ExpirationTime) in the RFC3339Nano format.
	// Also adds a custom serializer for Period to omit empty strings.
	// RFC3339Nano preserves sub-second precision for short timers; values without
	// fractional seconds round-trip as plain RFC3339, so on-disk format is
	// backwards-compatible with prior whole-second serializations.
	m := struct {
		RegisteredTime string          `json:"registeredTime,omitempty"`
		ExpirationTime string          `json:"expirationTime,omitempty"`
		Period         string          `json:"period,omitempty"`
		Data           json.RawMessage `json:"data,omitempty"`
		*reminderAlias
	}{
		reminderAlias: (*reminderAlias)(r),
	}

	if !r.RegisteredTime.IsZero() {
		m.RegisteredTime = r.RegisteredTime.Format(time.RFC3339Nano)
	}
	if !r.ExpirationTime.IsZero() {
		m.ExpirationTime = r.ExpirationTime.Format(time.RFC3339Nano)
	}

	m.Period = r.Period.String()
	if r.Data != nil {
		msg, err := r.Data.UnmarshalNew()
		if err != nil {
			return nil, err
		}
		switch mm := msg.(type) {
		case *wrapperspb.BytesValue:
			m.Data = mm.GetValue()
		default:
			d, err := protojson.Marshal(mm)
			if err != nil {
				return nil, err
			}
			m.Data = json.RawMessage(d)
		}
	}

	return json.Marshal(m)
}

func (r *Reminder) UnmarshalJSON(data []byte) error {
	type reminderAlias Reminder

	*r = Reminder{
		Period: NewEmptyReminderPeriod(),
	}

	// Parse RegisteredTime and ExpirationTime as RFC3339Nano dates.
	// RFC3339Nano accepts both fractional and non-fractional inputs, so it is
	// backwards-compatible with reminders previously serialized as RFC3339.
	m := &struct {
		ExpirationTime string          `json:"expirationTime"`
		RegisteredTime string          `json:"registeredTime"`
		Data           json.RawMessage `json:"data"`
		*reminderAlias
	}{
		reminderAlias: (*reminderAlias)(r),
	}
	err := json.Unmarshal(data, &m)
	if err != nil {
		return err
	}

	if len(m.Data) > 0 {
		r.Data, err = anypb.New(wrapperspb.Bytes(m.Data))
		if err != nil {
			return fmt.Errorf("failed to unmarshal data: %w", err)
		}
	}

	if m.RegisteredTime != "" {
		r.RegisteredTime, err = time.Parse(time.RFC3339Nano, m.RegisteredTime)
		if err != nil {
			return fmt.Errorf("failed to parse RegisteredTime: %w", err)
		}
	}

	if m.ExpirationTime != "" {
		r.ExpirationTime, err = time.Parse(time.RFC3339Nano, m.ExpirationTime)
		if err != nil {
			return fmt.Errorf("failed to parse ExpirationTime: %w", err)
		}
	}

	return nil
}

// MarshalBSON implements bson.Marshaler.
// It encodes the message into a map[string]any before calling bson.Marshal.
func (r *Reminder) MarshalBSON() ([]byte, error) {
	// We do this to make sure that the custom MarshalJSON above is invoked.
	// This round-trip via JSON is not great, but it works.
	j, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var dec map[string]any
	err = json.Unmarshal(j, &dec)
	if err != nil {
		return nil, err
	}
	return bson.Marshal(dec)
}

// String implements fmt.Stringer and is used for debugging.
func (r Reminder) String() string {
	hasData := r.Data != nil
	dueTime := "nil"
	if !r.RegisteredTime.IsZero() {
		dueTime = "'" + r.RegisteredTime.Format(time.RFC3339Nano) + "'"
	}
	expirationTime := "nil"
	if !r.ExpirationTime.IsZero() {
		expirationTime = "'" + r.ExpirationTime.Format(time.RFC3339Nano) + "'"
	}
	period := r.Period.String()
	if period == "" {
		period = "nil"
	} else {
		period = "'" + period + "'"
	}

	return fmt.Sprintf(
		"name='%s' hasData=%t period=%s dueTime=%s expirationTime=%s",
		r.Key(), hasData, period, dueTime, expirationTime,
	)
}

func (r *Reminder) RequiresUpdating(new *Reminder) bool {
	// If the reminder is different, short-circuit
	if r.ActorID != new.ActorID ||
		r.ActorType != new.ActorType ||
		r.Name != new.Name {
		return false
	}

	return r.DueTime != new.DueTime ||
		r.Period != new.Period ||
		!new.ExpirationTime.IsZero() ||
		(!r.ExpirationTime.IsZero() && new.ExpirationTime.IsZero()) ||
		!reflect.DeepEqual(r.Data, new.Data)
}

// parseReminderTime is a thin wrapper around timeutils.ParseTime preserving
// sub-second precision so short timers fire at their requested duration rather
// than at the prior whole-second boundary.
func parseReminderTime(val string, now *time.Time) (time.Time, error) {
	return timeutils.ParseTime(val, now)
}
