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

package daprd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failRecorder struct{ failed bool }

func (f *failRecorder) Errorf(string, ...any) { f.failed = true }

// A metadata read that fails, as one does once the test's context is canceled
// under a poll's check that outlived its test, must fail the check and leave
// the actor runtime's fields readable.
func TestGetMetaActorRuntimeFailedRead(t *testing.T) {
	d := New(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var rec failRecorder
	rt := d.GetMetaActorRuntime(&rec, ctx)
	assert.True(t, rec.failed)
	require.NotNil(t, rt)
	assert.Empty(t, rt.ActiveActors)

	rec = failRecorder{}
	assert.Empty(t, d.PlacementStatus(&rec, ctx))
	assert.True(t, rec.failed)

	rec = failRecorder{}
	n, hosted := d.ActiveActorCount(&rec, ctx, "anytype")
	assert.Zero(t, n)
	assert.False(t, hosted)
	assert.True(t, rec.failed)
}
