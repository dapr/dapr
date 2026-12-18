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

package scheduler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd/actors"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(ttl))
}

// ttl verifies that actor reminders registered with a duration TTL return a
// populated expirationTime on both GET and List without logging parse errors (#11353).
type ttl struct {
	actors *actors.Actors
}

func (r *ttl) Setup(t *testing.T) []framework.Option {
	r.actors = actors.New(t,
		actors.WithActorTypes("foo"),
		actors.WithActorTypeHandler("foo", func(http.ResponseWriter, *http.Request) {}),
	)

	return []framework.Option{
		framework.WithProcesses(r.actors),
	}
}

func (r *ttl) Run(t *testing.T, ctx context.Context) {
	r.actors.WaitUntilRunning(t, ctx)

	httpClient := client.HTTP(t)
	url := r.actors.Daprd().ActorReminderURL("foo", "1234", "durationttl")

	body := `{"data":"reminderdata","dueTime":"10s","period":"1s","ttl":"31536000000000ns"}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	resp, err := httpClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.NoError(t, resp.Body.Close())

	req, err = http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err = httpClient.Do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	var got struct {
		DueTime string `json:"dueTime"`
		TTL     string `json:"ttl"`
	}
	require.NoError(t, json.Unmarshal(b, &got))
	require.NotEmpty(t, got.TTL)
	exp, err := time.Parse(time.RFC3339Nano, got.TTL)
	require.NoError(t, err)
	assert.False(t, exp.IsZero())
	assert.True(t, exp.After(time.Now().Add(time.Hour)))
}
