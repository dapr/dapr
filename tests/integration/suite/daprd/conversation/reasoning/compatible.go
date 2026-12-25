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

package reasoning

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	rtv1 "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/tests/integration/framework"
	"github.com/dapr/dapr/tests/integration/framework/client"
	"github.com/dapr/dapr/tests/integration/framework/process/daprd"
	prochttp "github.com/dapr/dapr/tests/integration/framework/process/http"
	"github.com/dapr/dapr/tests/integration/suite"
)

func init() {
	suite.Register(new(compatible))
}

// compatible tests that the reasoning a caller sends back on an assistant
// message reaches an OpenAI-compatible model endpoint, in the field each
// component uses for it, and that the reasoning the endpoint returns reaches
// the caller.
type compatible struct {
	srv   *prochttp.HTTP
	daprd *daprd.Daprd

	lock sync.Mutex
	// messages holds the messages of the last request for each component.
	messages map[string][]map[string]any
}

func (c *compatible) Setup(t *testing.T) []framework.Option {
	c.messages = make(map[string][]map[string]any)

	// Each component has its own endpoint path, so the server can tell the
	// requests apart.
	c.srv = prochttp.New(t, prochttp.WithHandlerFunc("/", func(w http.ResponseWriter, r *http.Request) {
		name, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/chat/completions")
		if !ok {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.lock.Lock()
		c.messages[name] = body.Messages
		c.lock.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"answer","reasoning":"new thought"},"finish_reason":"stop"}]}`)
	}))

	c.daprd = daprd.New(t,
		daprd.WithResourceFiles(fmt.Sprintf(`
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: openai
spec:
  type: conversation.openai
  version: v1
  metadata:
  - name: key
    value: test-key
  - name: endpoint
    value: %[1]s/openai
---
apiVersion: dapr.io/v1alpha1
kind: Component
metadata:
  name: ollama
spec:
  type: conversation.ollama
  version: v1
  metadata:
  - name: endpoint
    value: %[1]s/ollama
`, fmt.Sprintf("http://localhost:%d", c.srv.Port()))),
	)

	return []framework.Option{
		framework.WithProcesses(c.srv, c.daprd),
	}
}

func (c *compatible) Run(t *testing.T, ctx context.Context) {
	c.daprd.WaitUntilRunning(t, ctx)

	httpClient := client.HTTP(t)
	grpcClient := c.daprd.GRPCClient(t, ctx)

	for name, field := range map[string]string{
		"openai": "reasoning_content",
		"ollama": "reasoning",
	} {
		t.Run(name+"/http", func(t *testing.T) {
			postURL := fmt.Sprintf("http://%s/v1.0-alpha2/conversation/%s/converse", c.daprd.HTTPAddress(), name)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, postURL, strings.NewReader(`{"inputs":[{"messages":[
				{"ofUser":{"content":[{"text":"one"}]}},
				{"ofAssistant":{"content":[{"text":"two"}],"reasoning":"http thought"}},
				{"ofUser":{"content":[{"text":"three"}]}}
			]}]}`))
			require.NoError(t, err)
			resp, err := httpClient.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

			c.assertSent(t, name, field, "http thought")
			assert.Contains(t, string(body), `"reasoning":"new thought"`)
		})

		t.Run(name+"/grpc", func(t *testing.T) {
			user := func(text string) *rtv1.ConversationMessage {
				return &rtv1.ConversationMessage{MessageTypes: &rtv1.ConversationMessage_OfUser{
					OfUser: &rtv1.ConversationMessageOfUser{
						Content: []*rtv1.ConversationMessageContent{{Text: text}},
					},
				}}
			}
			resp, err := grpcClient.ConverseAlpha2(ctx, &rtv1.ConversationRequestAlpha2{
				Name: name,
				Inputs: []*rtv1.ConversationInputAlpha2{{Messages: []*rtv1.ConversationMessage{
					user("one"),
					{MessageTypes: &rtv1.ConversationMessage_OfAssistant{
						OfAssistant: &rtv1.ConversationMessageOfAssistant{
							Content:   []*rtv1.ConversationMessageContent{{Text: "two"}},
							Reasoning: new("grpc thought"),
						},
					}},
					user("three"),
				}}},
			})
			require.NoError(t, err)

			c.assertSent(t, name, field, "grpc thought")
			require.Len(t, resp.GetOutputs(), 1)
			require.Len(t, resp.GetOutputs()[0].GetChoices(), 1)
			assert.Equal(t, "new thought", resp.GetOutputs()[0].GetChoices()[0].GetMessage().GetReasoning())
		})
	}
}

// assertSent checks that the endpoint got the reasoning on the assistant
// message only.
func (c *compatible) assertSent(t *testing.T, name, field, reasoning string) {
	t.Helper()

	c.lock.Lock()
	defer c.lock.Unlock()
	messages := c.messages[name]
	require.Len(t, messages, 3)
	assert.Equal(t, "assistant", messages[1]["role"])
	assert.Equal(t, reasoning, messages[1][field])
	assert.NotContains(t, messages[0], field)
	assert.NotContains(t, messages[2], field)
}
