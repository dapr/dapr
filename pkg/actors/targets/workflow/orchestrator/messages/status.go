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

package messages

import (
	"errors"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dapr/durabletask-go/api"
)

const (
	ErrorTypeAccessPolicyDenied    = "WorkflowAccessPolicyDenied"
	ErrorMessageAccessPolicyDenied = "access denied by workflow access policy"
	ErrorTypeAlreadyExists         = "WorkflowInstanceAlreadyExists"
)

func IsPermissionDenied(err error) bool {
	return hasGRPCStatusCode(err, codes.PermissionDenied)
}

func IsAlreadyExists(err error) bool {
	return hasGRPCStatusCode(err, codes.AlreadyExists)
}

// IsInstanceNotFound reports api.ErrInstanceNotFound, including when actor
// invocation flattened it to a wire string (suffix match, as recursive purge
// does).
func IsInstanceNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, api.ErrInstanceNotFound) {
		return true
	}
	return strings.HasSuffix(err.Error(), api.ErrInstanceNotFound.Error())
}

// IsMessageTooLarge reports a gRPC ResourceExhausted for a message over a
// size limit, the sender's or the receiver's: the same request fails again.
// Other ResourceExhausted errors, such as a full scheduler store, can clear.
func IsMessageTooLarge(err error) bool {
	return hasGRPCStatusCode(err, codes.ResourceExhausted) &&
		strings.Contains(GRPCStatusMessage(err), "larger than max")
}

// hasGRPCStatusCode checks whether the error (possibly wrapped) contains the
// given gRPC status code. Walks both single-error and multi-error chains.
func hasGRPCStatusCode(err error, code codes.Code) bool {
	if err == nil {
		return false
	}

	// Try direct gRPC status extraction.
	if st, ok := status.FromError(err); ok && st.Code() == code {
		return true
	}

	// Walk the full error chain. errors.As traverses both Unwrap() error
	// and Unwrap() []error chains (multi-error wrappers like errors.Join).
	var wrapped interface{ GRPCStatus() *status.Status }
	if errors.As(err, &wrapped) {
		if wrapped.GRPCStatus().Code() == code {
			return true
		}
	}

	return false
}

// GRPCStatusMessage returns the message of the first gRPC status found in the
// error chain (including wrapped or joined errors), so surfaced failure
// messages are stable even when the original status error is wrapped.
func GRPCStatusMessage(err error) string {
	var gs interface{ GRPCStatus() *status.Status }
	if errors.As(err, &gs) {
		return gs.GRPCStatus().Message()
	}
	return err.Error()
}
