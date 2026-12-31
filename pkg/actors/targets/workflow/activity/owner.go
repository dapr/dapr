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

package activity

import (
	"context"
	"errors"
	"fmt"
	"time"

	actorerrors "github.com/dapr/dapr/pkg/actors/errors"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/activity/inflight"
	"github.com/dapr/dapr/pkg/actors/targets/workflow/common"
	diag "github.com/dapr/dapr/pkg/diagnostics"
	wferrors "github.com/dapr/dapr/pkg/runtime/wfengine/errors"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
	"github.com/dapr/durabletask-go/api"
	"github.com/dapr/durabletask-go/api/protos"
	"github.com/dapr/durabletask-go/backend"
)

// InflightCacheTTL keeps the cached outcome of a finished activity around for
// up to this long so cron retries that arrive after the owner has finished (or
// are still in flight when the owner finishes) become followers and ack SUCCESS
// without dispatching a duplicate WorkItem to the SDK. The orchestrator refuses
// a reminder-borne result of an unsaved turn until this long plus
// common.SchedulingDurableWindow after the result's timestamp.
const InflightCacheTTL = common.DefaultInflightCacheTTL

// execution is one activity execution in flight: the WorkItem handed to the
// engine plus everything needed to publish its result and finalise its
// inflight entry. Every field is an argument snapshot or factory-level
// read-only state, so the detached publish watcher remains valid after the
// *activity it started on has been recycled (HaltAll/HaltNonHosted).
type execution struct {
	actorID      string
	key          string
	call         *inflight.Call
	unregister   func()
	callback     chan bool
	wi           *backend.ActivityWorkItem
	activityName string
	workflowID   string
	// parentExecutionID is the execution ID of the workflow generation that
	// dispatched the activity, empty when the dispatching daprd predates it.
	parentExecutionID string
	// durable is settled once the result is published to the parent
	// workflow, or with the error that stopped the publish. The backend can
	// wait for it before it answers the worker.
	durable *todo.Durable
	// inReminder is set once the result went into an activity-result
	// reminder.
	inReminder bool

	// start anchors the execution-duration metric; set once the engine has
	// accepted the WorkItem.
	start time.Time
}

// settle finalises the inflight entry for key with an execution's outcome.
// Finish comes FIRST and the release second: the reverse order opens a window
// in which a new arrival becomes owner of a fresh call while followers are
// still parked on this one, and so dispatches a second work item for the same
// task. A success is cached for InflightCacheTTL so a retry that arrived while
// the owner ran acks as a follower; a failure is released at once so later
// retries contend fresh instead of reading it for the full TTL.
func (f *factory) settle(key string, call *inflight.Call, err error) {
	call.Finish(err)
	if err == nil {
		f.inflight.ReleaseAfter(key, call, common.InflightCacheTTL())
		return
	}
	f.inflight.Release(key, call)
}

// settleExecution settles an execution's inflight entry and its Durable with
// the same outcome.
func (f *factory) settleExecution(ex *execution, err error) {
	f.settle(ex.key, ex.call, err)
	if ex.inReminder {
		// The parent workflow drops a refused reminder by the age of its
		// result, however long the publish took. End the cache by that age
		// too, or a turn that runs again after the drop still follows it.
		age := time.Since(ex.wi.Result.GetTimestamp().AsTime())
		f.inflight.ReleaseAfter(ex.key, ex.call, common.InflightCacheTTL()-age)
	}
	ex.durable.Settle(err)
}

// runOwned drives a single activity execution from WorkItem dispatch through
// to publishing the result back to the workflow actor. Exactly one arrival per
// inflight key runs it at a time (the owner), outside the actor lock: the
// inflight entry claimed in executeActivity is the execution guard. On caller
// ctx cancellation it hands off to the factory's detached watcher so the
// WorkItem already in the durabletask queue still has its result published,
// and returns ctx.Err() so the caller can surface the cancellation.
func (a *activity) runOwned(ctx context.Context, key string, call *inflight.Call, activityName, workflowID string, taskEvent *backend.HistoryEvent, invocation *protos.ActivityInvocation, pull bool) error {
	// The app reports completion through this callback channel; there is no
	// execution timeout, activities may run for hours.
	callback := make(chan bool, 1)
	durable := todo.NewDurable()
	ex := &execution{
		actorID:           a.actorID,
		key:               key,
		call:              call,
		unregister:        func() {},
		callback:          callback,
		durable:           durable,
		activityName:      activityName,
		workflowID:        workflowID,
		parentExecutionID: invocation.GetParentExecutionId(),
		wi: &backend.ActivityWorkItem{
			SequenceNumber:  int64(taskEvent.GetEventId()),
			InstanceID:      api.InstanceID(workflowID),
			NewEvent:        taskEvent,
			Properties:      map[string]any{todo.CallbackChannelProperty: callback, todo.PullProperty: pull, todo.DurableProperty: durable},
			IncomingHistory: invocation.GetPropagatedHistory(),
		},
	}
	if a.registerResolver != nil {
		ex.unregister = a.registerResolver(workflowID, taskEvent.GetEventId(), func() { call.BeginResolve() })
	}

	log.Debugf("Activity actor '%s': scheduling activity '%s' for workflow with instanceId '%s'", a.actorID, activityReminderName, ex.wi.InstanceID)
	start := time.Now()
	err := a.scheduler(ctx, ex.wi)
	elapsed := diag.ElapsedSince(start)

	if errors.Is(err, actorerrors.ErrNoCapacity) {
		// Not executed: the scheduler queues the trigger again. Released, not
		// cached, so followers unpark into their own retries.
		ex.unregister()
		a.settleExecution(ex, err)
		return err
	}
	if err != nil {
		diag.DefaultWorkflowMonitoring.ActivityOperationEvent(ctx, activityName, diag.StatusRecoverable, elapsed)
		wfErr := wferrors.NewRecoverable(fmt.Errorf("failed to schedule an activity execution: %w", err))
		if errors.Is(err, context.DeadlineExceeded) {
			wfErr = wferrors.NewRecoverable(fmt.Errorf("timed-out trying to schedule an activity execution - this can happen if too many activities are running in parallel or if the workflow engine isn't running: %w", err))
		}
		ex.unregister()
		a.settleExecution(ex, wfErr)
		return wfErr
	}
	diag.DefaultWorkflowMonitoring.ActivityOperationEvent(ctx, activityName, diag.StatusSuccess, elapsed)

	// If ctx cancels before the SDK callback (the WatchJobs stream dropped,
	// or the actor framework cancelled because the app went unhealthy), hand
	// off to the detached watcher so the queued WorkItem still has its result
	// published and the inflight entry finalised; retries arriving meanwhile
	// follow the watcher's outcome via call.Done.
	ex.start = time.Now()
	evicted := call.Done()
	for {
		select {
		case <-ctx.Done():
			a.watchAndPublish(ctx, ex)
			return ctx.Err()
		case <-evicted:
			// The claim was evicted as stale; see watchAndPublish.
			durable.Settle(call.Err())
			evicted = nil
		case completed := <-callback:
			if cancelBeforePublishForTest() {
				// TEST INJECTION: the result is in hand but the context
				// carrying it is cut, exactly as a placement drain leaves it.
				log.Warnf("TEST INJECTION: cancelling before publish for activity actor '%s'", a.actorID)
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			return a.publishOwned(ctx, ex, completed)
		}
	}
}
