/*
Copyright 2023 The Dapr Authors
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
package metadata

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	procdaprd "github.com/dapr/dapr/tests/integration/framework/process/daprd"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(publicbodylimit))
}

// publicbodylimit ensures the public port, which takes no API token, applies
// the max body size to the metadata endpoint like the API port does.
type publicbodylimit struct {
	daprd *procdaprd.Daprd
}

func (p *publicbodylimit) Setup(t *testing.T) []framework.Option {
	p.daprd = procdaprd.New(t, procdaprd.WithMaxBodySize("1Ki"))

	return []framework.Option{
		framework.WithProcesses(p.daprd),
	}
}

func (p *publicbodylimit) Run(t *testing.T, ctx context.Context) {
	p.daprd.WaitUntilRunning(t, ctx)

	for name, port := range map[string]int{
		"api":    p.daprd.HTTPPort(),
		"public": p.daprd.PublicPort(),
	} {
		url := fmt.Sprintf("http://localhost:%d/v1.0/metadata", port)

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, strings.NewReader("{}"))
		require.NoError(t, err)
		resp, err := client.HTTP(t).Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode, name)

		req, err = http.NewRequestWithContext(ctx, http.MethodGet, url, strings.NewReader("{}"+strings.Repeat(" ", 2048)))
		require.NoError(t, err)
		resp, err = client.HTTP(t).Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
	}
}
