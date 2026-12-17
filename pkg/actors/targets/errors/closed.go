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

package errors

import (
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type closed struct {
	method string
}

type closedUnavailableError struct {
	closed
}

func NewClosed(method string) error {
	return &closed{method: method}
}

// NewClosedUnavailable returns a closed error that gRPC surfaces as
// Unavailable, for an actor closed by a lifecycle event that callers can retry.
func NewClosedUnavailable(method string) error {
	return &closedUnavailableError{closed{method: method}}
}

func (c *closed) Error() string {
	return "actor is closed, cannot handle " + c.method
}

func (c *closedUnavailableError) Unwrap() error {
	return &c.closed
}

func (c *closedUnavailableError) GRPCStatus() *status.Status {
	return status.New(codes.Unavailable, c.Error())
}

func IsClosed(err error) bool {
	var c *closed
	return errors.As(err, &c)
}
