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

package workflow

import (
	"context"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/dapr/durabletask-go/api/protos"
)

// RouteComplete is a worker's connection that sends its CompleteActivityTask
// calls to Other, as a load balancer in front of the sidecars can, and every
// other call to the embedded connection, the daprd the worker streams from.
type RouteComplete struct {
	grpc.ClientConnInterface
	Other grpc.ClientConnInterface

	// DropToken sends each report without its completion token, as the JS
	// worker does; DropTokenIf, when set, those it returns true for.
	DropToken   bool
	DropTokenIf func(*protos.ActivityResponse) bool
	// Duplicate also sends each report to this connection, after Other.
	Duplicate grpc.ClientConnInterface
	// DropFailed answers the worker OK for a report that failed, as a worker
	// without the report-retry fix drops a report it failed to send.
	DropFailed bool

	// Reports counts the reports the worker sent, Answered those answered
	// OK, and Failed each call to Other or Duplicate that failed.
	Reports  atomic.Int32
	Answered atomic.Int32
	Failed   atomic.Int32
}

func (r *RouteComplete) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	if method != protos.TaskHubSidecarService_CompleteActivityTask_FullMethodName {
		return r.ClientConnInterface.Invoke(ctx, method, args, reply, opts...)
	}
	r.Reports.Add(1)
	resp := args.(*protos.ActivityResponse)
	if r.DropToken || (r.DropTokenIf != nil && r.DropTokenIf(resp)) {
		resp = proto.Clone(resp).(*protos.ActivityResponse)
		resp.CompletionToken = ""
	}
	if err := r.Other.Invoke(ctx, method, resp, reply, opts...); err != nil {
		r.Failed.Add(1)
		if r.DropFailed {
			return nil
		}
		return err
	}
	if r.Duplicate != nil {
		if err := r.Duplicate.Invoke(ctx, method, resp, reply, opts...); err != nil {
			r.Failed.Add(1)
			return err
		}
	}
	r.Answered.Add(1)
	return nil
}
