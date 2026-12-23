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

package emptymetadata

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/anypb"

	commonv1 "github.com/dapr/dapr/pkg/proto/common/v1"
	internalv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd/actors"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(callactor))
}

// callactor ensures a CallActor from a peer carrying metadata
// entries with no values is answered by the actor, rather than crashing the
// sidecar hosting it.
type callactor struct {
	actors *actors.Actors
}

func (c *callactor) Setup(t *testing.T) []framework.Option {
	c.actors = actors.New(t,
		actors.WithActorTypes("mytype"),
		actors.WithActorTypeHandler("mytype", func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte("hi"))
		}),
	)

	return []framework.Option{
		framework.WithProcesses(c.actors),
	}
}

func (c *callactor) Run(t *testing.T, ctx context.Context) {
	c.actors.WaitUntilRunning(t, ctx)

	client := c.actors.Daprd().InternalGRPCClient(t, ctx, nil, "", "")

	req := func(md map[string]*internalv1pb.ListStringValue) *internalv1pb.InternalInvokeRequest {
		return &internalv1pb.InternalInvokeRequest{
			Ver:      internalv1pb.APIVersion_V1,
			Actor:    &internalv1pb.Actor{ActorType: "mytype", ActorId: "1"},
			Message:  &commonv1.InvokeRequest{Method: "foo", Data: new(anypb.Any)},
			Metadata: md,
		}
	}

	resp, err := client.CallActor(ctx, req(map[string]*internalv1pb.ListStringValue{
		"content-type": {},
		"x-custom":     {},
	}))
	require.NoError(t, err)
	assert.Equal(t, "hi", string(resp.GetMessage().GetData().GetValue()))

	// The sidecar must still be serving afterwards.
	resp, err = client.CallActor(ctx, req(nil))
	require.NoError(t, err)
	assert.Equal(t, "hi", string(resp.GetMessage().GetData().GetValue()))
}
