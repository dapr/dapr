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

package nameresolution

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(pertest))
}

// pertest checks that each test has its own SQLite name-resolution database
// on darwin. The daprds of one test resolve each other, and a write lock on
// the database of another test does not block them. The subtest stands for
// another test: it has its own *testing.T, so it gets its own database, as
// another test case does.
type pertest struct {
	daprd1 *daprd.Daprd
	daprd2 *daprd.Daprd
}

func (p *pertest) Setup(t *testing.T) []framework.Option {
	if runtime.GOOS != "darwin" {
		t.Skip("Only darwin uses the SQLite name resolver in the integration tests")
	}

	app := prochttp.New(t, prochttp.WithHandlerFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("hello"))
	}))

	p.daprd1 = daprd.New(t)
	p.daprd2 = daprd.New(t, daprd.WithAppPort(app.Port()))

	return []framework.Option{
		framework.WithProcesses(app, p.daprd1, p.daprd2),
	}
}

func (p *pertest) Run(t *testing.T, ctx context.Context) {
	p.daprd1.WaitUntilRunning(t, ctx)
	p.daprd2.WaitUntilRunning(t, ctx)

	url := fmt.Sprintf("http://%s/v1.0/invoke/%s/method/hello", p.daprd1.HTTPAddress(), p.daprd2.AppID())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := client.HTTP(t).Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Equal(t, "hello", string(body))

	t.Run("a write lock on the database of another test does not block shutdown", func(t *testing.T) {
		var nrConfig struct {
			ConnectionString string `json:"connectionString"`
		}
		spec := daprd.NameResolutionSpec(t)
		require.Equal(t, "sqlite", spec.Component)
		require.NoError(t, json.Unmarshal(spec.Configuration.Raw, &nrConfig))

		db, err := sql.Open("sqlite", "file:"+nrConfig.ConnectionString+"?_pragma=busy_timeout(5000)")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })

		conn, err := db.Conn(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, conn.Close()) })
		_, err = conn.ExecContext(ctx, "BEGIN EXCLUSIVE")
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := conn.ExecContext(context.Background(), "ROLLBACK")
			assert.NoError(t, err)
		})

		// At shutdown, a daprd deletes its host from the name-resolution
		// database. If the delete fails, daprd exits with code 1.
		p.daprd1.Cleanup(t)
		p.daprd2.Cleanup(t)
	})
}
