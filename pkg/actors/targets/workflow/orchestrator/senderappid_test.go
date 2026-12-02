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

package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"

	internalsv1pb "github.com/dapr/dapr/pkg/proto/internals/v1"
	"github.com/dapr/dapr/pkg/runtime/wfengine/todo"
)

func Test_senderAppID(t *testing.T) {
	o := &orchestrator{factory: &factory{appID: "self"}}

	assert.Empty(t, o.senderAppID("", ""))
	assert.Equal(t, "named", o.senderAppID("", "named"))
	assert.Equal(t, "named", o.senderAppID("self", "named"))
	assert.Equal(t, "other", o.senderAppID("other", "named"))

	md := internalsv1pb.NewInternalInvokeRequest("RecursivePurgeWorkflowState").
		WithMetadata(map[string][]string{todo.MetadataSenderAppID: {"named"}}).
		GetMetadata()
	assert.Equal(t, "named", namedAppID(md))
	assert.Empty(t, namedAppID(nil))
}
