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

package statuslabel

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	compv1pb "github.com/dapr/dapr/pkg/proto/components/v1"
	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	procbinding "github.com/dapr/dapr/tests/integration/framework/process/binding"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/framework/process/grpc/app"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(binding))
}

// binding verifies that undefined status codes a gRPC app returns for input
// binding events share one metric label value.
type binding struct {
	daprd   *daprd.Daprd
	binding *procbinding.Binding
	calls   atomic.Uint32
}

func (b *binding) Setup(t *testing.T) []framework.Option {
	srv := app.New(t,
		app.WithOnBindingEventFn(func(context.Context, *rtv1.BindingEventRequest) (*rtv1.BindingEventResponse, error) {
			return nil, status.Error(codes.Code(undefinedBase+b.calls.Add(1)), "failed")
		}),
	)

	b.binding = procbinding.New(t)

	b.daprd = daprd.New(t,
		daprd.WithAppPort(srv.Port(t)),
		daprd.WithAppProtocol("grpc"),
		daprd.WithSocket(t, b.binding.Socket()),
		daprd.WithResourceFiles(fmt.Sprintf(`apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: 'mybinding'
spec:
  type: bindings.%s
  version: v1
  metadata:
  - name: direction
    value: "input"
`, b.binding.SocketName())),
	)

	return []framework.Option{
		framework.WithProcesses(srv, b.binding, b.daprd),
	}
}

func (b *binding) Run(t *testing.T, ctx context.Context) {
	b.daprd.WaitUntilRunning(t, ctx)

	for range undefinedCalls {
		<-b.binding.SendMessage(&compv1pb.ReadResponse{Data: []byte("hello")})
	}
	assert.Equal(t, uint32(undefinedCalls), b.calls.Load())

	var undefined float64
	for name, v := range b.daprd.Metrics(t, ctx).All() {
		assert.NotContains(t, name, "Code(4")
		if strings.HasPrefix(name, "dapr_grpc_io_server_completed_rpcs|") &&
			strings.Contains(name, "OnBindingEvent") &&
			strings.HasSuffix(name, "|grpc_server_status:Unknown") {
			undefined += v
		}
	}
	assert.InDelta(t, float64(undefinedCalls), undefined, 0)
}
