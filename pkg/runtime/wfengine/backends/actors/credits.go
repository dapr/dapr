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
	"sync"
)

// notifier hands out a channel that is closed on the next Notify, so a reader
// can wait for a change and then read the latest value.
type notifier struct {
	lock sync.Mutex
	ch   chan struct{}
}

func (n *notifier) wait() <-chan struct{} {
	n.lock.Lock()
	defer n.lock.Unlock()
	if n.ch == nil {
		n.ch = make(chan struct{})
	}
	return n.ch
}

func (n *notifier) notify() {
	n.lock.Lock()
	defer n.lock.Unlock()
	if n.ch != nil {
		close(n.ch)
		n.ch = nil
	}
}

// reserveActivity counts an activity work item with no granted slot, even
// past the activity cap.
func (abe *Actors) reserveActivity() {
	abe.activityCommitted.Add(1)
	abe.activityFree.notify()
}

func (abe *Actors) releaseActivity() {
	abe.activityCommitted.Add(-1)
	abe.activityFree.notify()
}

// ReserveActivitySlot holds a free activity slot for a pull grant, or returns
// false at the activity cap. The grant's activity takes the slot over.
func (abe *Actors) ReserveActivitySlot() bool {
	for {
		c := abe.activityCommitted.Load()
		if c >= abe.activityCap {
			return false
		}
		if abe.activityCommitted.CompareAndSwap(c, c+1) {
			abe.activityFree.notify()
			return true
		}
	}
}

// ReleaseActivitySlot gives back a slot held for a pull grant.
func (abe *Actors) ReleaseActivitySlot() {
	abe.releaseActivity()
}

// ActivityFreeSlots returns the number of activity work items this sidecar can
// take before reaching its activity cap, counting every activity and granted
// slot it holds whatever the dispatch mode, and a channel closed on the next
// change. The channel is taken before the count so no change is missed.
func (abe *Actors) ActivityFreeSlots() (uint32, <-chan struct{}) {
	changed := abe.activityFree.wait()
	//nolint:gosec // bounded by activityCap, an int32
	return uint32(max(0, abe.activityCap-abe.activityCommitted.Load())), changed
}
