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

package grpc

import (
	"context"

	"google.golang.org/grpc"
)

type route struct {
	grpc.ClientConnInterface
	method string
	other  grpc.ClientConnInterface
}

// RouteMethod returns a connection that sends unary calls of method to other,
// and every other call and stream to conn, as a load balancer in front of
// several daprds can.
func RouteMethod(conn grpc.ClientConnInterface, method string, other grpc.ClientConnInterface) grpc.ClientConnInterface {
	return &route{ClientConnInterface: conn, method: method, other: other}
}

func (r *route) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	if method == r.method {
		return r.other.Invoke(ctx, method, args, reply, opts...)
	}
	return r.ClientConnInterface.Invoke(ctx, method, args, reply, opts...)
}
