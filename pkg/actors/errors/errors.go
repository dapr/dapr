/*
Copyright 2023 The Dapr Authors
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

package errors

import (
	"errors"

	"google.golang.org/grpc/codes"

	invokev1 "github.com/dapr/dapr/pkg/messaging/v1"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
)

// ErrReminderCanceled is returned when the reminder has been canceled.
var ErrReminderCanceled = errors.New("reminder has been canceled")

// ErrTimerFireNotLocal is returned when a timer fire is dropped because the
// actor is no longer hosted on this instance.
var ErrTimerFireNotLocal = errors.New("timer fire dropped: actor is no longer hosted on this instance")

// ErrTimerFireStale is returned when a timer fire is dropped because the
// timer was deleted or replaced while the fire waited to run.
var ErrTimerFireStale = errors.New("timer fire dropped: timer was removed")

// ErrCreatingActor is returned when the table cannot create an actor because its not registered.
var ErrCreatingActor = errors.New("failed to create actor")

// ErrNotRegistered is wrapped by ErrCreatingActor errors whose cause is that
// the actor type is not registered on this host.
var ErrNotRegistered = errors.New("not registered")

// ErrNoCapacity is returned for a pull-dispatched reminder this host cannot
// take now: it has no free slot, or no longer hosts the actor type. Nothing
// ran, and the scheduler queues the trigger again for another sidecar.
var ErrNoCapacity = errors.New("no capacity for a pull-dispatched reminder")

// ActorMovedError names the host that owns a NoForward reminder's actor.
type ActorMovedError struct {
	Address string
}

func (e *ActorMovedError) Error() string {
	return "actor moved to " + e.Address
}

// ActorError is an error returned by an Actor via a header + body in the method's response.
type ActorError struct {
	body        []byte
	headers     map[string]*internalv1pb.ListStringValue
	contentType string
	statusCode  int
	message     string
}

func NewActorError(res *internalv1pb.InternalInvokeResponse) error {
	if res == nil {
		return errors.New("could not parse actor error: no response object")
	}

	statusCode := int(res.GetStatus().GetCode())
	if !res.IsHTTPResponse() {
		// TODO: fix type
		//nolint:gosec
		statusCode = invokev1.HTTPStatusFromCode(codes.Code(statusCode))
	}

	msg := res.GetMessage()
	return &ActorError{
		body:        msg.GetData().GetValue(),
		headers:     res.GetHeaders(),
		contentType: msg.GetContentType(),
		statusCode:  statusCode,
		message:     "actor error with details in body",
	}
}

func (e *ActorError) Error() string {
	return e.message
}

func (e *ActorError) Headers() invokev1.DaprInternalMetadata {
	return e.headers
}

func (e *ActorError) ContentType() string {
	return e.contentType
}

func (e *ActorError) StatusCode() int {
	return e.statusCode
}

func (e *ActorError) Body() []byte {
	return e.body
}

func As(err error) (*ActorError, bool) {
	var actorError *ActorError
	if errors.As(err, &actorError) {
		return actorError, true
	}

	return nil, false
}

func Is(err error) bool {
	var actorError *ActorError
	return errors.As(err, &actorError)
}
