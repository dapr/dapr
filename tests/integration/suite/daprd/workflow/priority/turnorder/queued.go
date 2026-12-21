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

package turnorder

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework/process/logline"
	"github.com/dapr/durabletask-go/api"
)

// waitQueued waits until daprd has queued a turn of each of ids for its
// workflow slot. daprd logs this line for a turn just before it joins the
// queue (pkg/runtime/wfengine/backends/actors), with no I/O in between, so
// unlike a fixed pause it holds however slow the state store is.
func waitQueued(t *testing.T, ll *logline.LogLine, ids ...api.InstanceID) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, id := range ids {
			assert.Positive(c, ll.Count(string(id)+": scheduling workflow execution with durabletask engine"), string(id))
		}
	}, time.Second*10, time.Millisecond*10)
}
