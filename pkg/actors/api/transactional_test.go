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

package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/components-contrib/state"
)

func TestTransactionalUpsertFirstWrite(t *testing.T) {
	op, err := TransactionalUpsert{Key: "k", Value: "v"}.StateOperation("base||", StateOperationOpts{})
	require.NoError(t, err)
	assert.Empty(t, op.(state.SetRequest).Options.Concurrency)

	op, err = TransactionalUpsert{Key: "k", Value: "v", FirstWrite: true}.StateOperation("base||", StateOperationOpts{})
	require.NoError(t, err)
	req := op.(state.SetRequest)
	assert.Equal(t, state.FirstWrite, req.Options.Concurrency)
	assert.Equal(t, "base||k", req.Key)
}

// A request decoded from its JSON form cannot ask for a first write, and a
// firstWrite key of any type is ignored, as before the field existed.
func TestTransactionalOperationFirstWriteFromRequest(t *testing.T) {
	for _, firstWrite := range []any{true, "yes"} {
		op, err := TransactionalOperation{
			Operation: Upsert,
			Request:   map[string]any{"key": "k", "value": "v", "firstWrite": firstWrite},
		}.StateOperation("base||", StateOperationOpts{})
		require.NoError(t, err)
		req := op.(state.SetRequest)
		assert.Empty(t, req.Options.Concurrency)
		assert.Equal(t, "base||k", req.Key)
		assert.Equal(t, "v", req.Value)
	}
}
