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

package todo

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A workflow instance ID can equal an activity's task key, so a Durable is
// only handed to calls expecting a result of its own task type.
func TestDurablesKeepTaskTypesApart(t *testing.T) {
	t.Parallel()

	const key = "wf::3::0"
	for _, token := range []string{"", "t1"} {
		t.Run("token "+token, func(t *testing.T) {
			t.Parallel()
			durables := NewDurables()
			workflow := durables.Expect("workflow", key, token)
			activity := durables.Expect("activity", key, token)

			durable := NewDurable()
			durables.Fulfil("activity", key, token, durable)

			assert.Same(t, durable, activity.Close())
			assert.Nil(t, workflow.Close())
		})
	}
}
