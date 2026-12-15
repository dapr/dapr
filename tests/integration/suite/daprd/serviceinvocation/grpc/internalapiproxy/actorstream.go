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

package internalapiproxy

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(actorstream))
}

// actorstream ensures an app cannot use its own daprd's gRPC proxy to
// call the internal CallActorStream method of another daprd under its daprd's identity.
type actorstream struct {
	caller *daprd.Daprd
	target *daprd.Daprd
}

func (i *actorstream) Setup(t *testing.T) []framework.Option {
	i.caller = daprd.New(t)
	i.target = daprd.New(t)

	return []framework.Option{
		framework.WithProcesses(i.caller, i.target),
	}
}

func (i *actorstream) Run(t *testing.T, ctx context.Context) {
	i.caller.WaitUntilRunning(t, ctx)
	i.target.WaitUntilRunning(t, ctx)

	pctx := metadata.AppendToOutgoingContext(ctx, "dapr-app-id", i.target.AppID())
	client := internalv1pb.NewServiceInvocationClient(i.caller.GRPCConn(t, ctx))

	stream, err := client.CallActorStream(pctx, internalv1pb.NewInternalInvokeRequest("foo").WithActor("mytype", "1"))
	if err == nil {
		_, err = stream.Recv()
	}
	require.Equal(t, codes.PermissionDenied, status.Code(err), "err: %v", err)
	assert.Contains(t, status.Convert(err).Message(), "internal API")
}
