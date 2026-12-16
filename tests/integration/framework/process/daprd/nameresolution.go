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
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	_ "modernc.org/sqlite"

	configapi "github.com/dapr/dapr/pkg/apis/configuration/v1alpha1"
)

// macOS 15+ blocks mDNS multicast for unsigned binaries, so daprds on darwin
// can't discover each other through the default standalone name resolver.
// There, daprds resolve app IDs through a SQLite database instead.
//
// Each test has its own database, keyed by its *testing.T. The daprds of a
// test case (created with the t given to Setup and Run) share one database, so
// they resolve each other. One database for all the parallel tests made every
// daprd wait for the same SQLite write lock: under load, a daprd failed with
// SQLITE_BUSY at startup or at shutdown. A daprd created with a subtest's t
// uses the database of that subtest, so daprds that call each other must be
// created with the same t.
var nrDBs sync.Map // *testing.T -> string

func useSQLiteNameResolution() bool {
	return runtime.GOOS == "darwin"
}

func sqliteNameResolutionDB(t *testing.T) string {
	t.Helper()

	if path, ok := nrDBs.Load(t); ok {
		return path.(string)
	}

	// The resolver sets journal_mode=WAL on each new connection. When the
	// daprds of a test start together on a new file, two of them can try to
	// change the journal mode at the same time. SQLite then returns
	// SQLITE_BUSY at once, without a busy wait, and the daprd fails to start.
	// The journal mode is stored in the file, so set it here, before any daprd
	// opens the file.
	// The resolver opens the path as a "file:" URI, so the path must not
	// contain '#' or '%'. A t.TempDir path can contain them, for example the
	// "#01" suffix of a duplicate subtest name.
	dir, err := os.MkdirTemp("", "dapr-integration-nr-") //nolint:usetesting // A t.TempDir path can contain '#' or '%'.
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	path := filepath.Join(dir, "nr.db")
	db, err := sql.Open("sqlite", "file:"+path)
	require.NoError(t, err)
	_, err = db.Exec("PRAGMA journal_mode=WAL")
	require.NoError(t, err)
	require.NoError(t, db.Close())

	actual, loaded := nrDBs.LoadOrStore(t, path)
	if !loaded {
		t.Cleanup(func() { nrDBs.Delete(t) })
	}
	return actual.(string)
}

// NameResolutionSpec returns the name resolution spec for tests that set one
// explicitly in a Configuration: mDNS, or SQLite on darwin.
func NameResolutionSpec(t *testing.T) *configapi.NameResolutionSpec {
	t.Helper()

	if !useSQLiteNameResolution() {
		return &configapi.NameResolutionSpec{Component: "mdns"}
	}

	b, err := json.Marshal(map[string]string{
		"connectionString": sqliteNameResolutionDB(t),
		// The 1s default is too tight on loaded macOS runners when many
		// concurrent invocations queue lookups on the database. 4s is the
		// most the default 5s updateInterval allows.
		"timeout": "4s",
	})
	require.NoError(t, err)

	return &configapi.NameResolutionSpec{
		Component: "sqlite",
		Configuration: &configapi.DynamicValue{
			JSON: apiextv1.JSON{Raw: b},
		},
	}
}

// NameResolutionJSON returns NameResolutionSpec as JSON, for tests that build
// Configuration manifests as raw strings.
func NameResolutionJSON(t *testing.T) string {
	t.Helper()

	b, err := json.Marshal(NameResolutionSpec(t))
	require.NoError(t, err)
	return string(b)
}

// nameResolutionConfig writes a standalone Configuration selecting the SQLite
// name resolver, or returns "" when the default mDNS resolver works.
func nameResolutionConfig(t *testing.T) string {
	t.Helper()

	if !useSQLiteNameResolution() {
		return ""
	}

	b, err := json.Marshal(map[string]any{
		"apiVersion": "dapr.io/v1alpha1",
		"kind":       "Configuration",
		"metadata":   map[string]string{"name": "nameresolution"},
		"spec": map[string]any{
			"nameResolution": NameResolutionSpec(t),
		},
	})
	require.NoError(t, err)

	f := filepath.Join(t.TempDir(), "nameresolution.yaml")
	require.NoError(t, os.WriteFile(f, b, 0o600))
	return f
}
