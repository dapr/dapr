package universal

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"

	"github.com/dapr/components-contrib/conversation"
	"github.com/dapr/components-contrib/conversation/echo"
	"github.com/dapr/components-contrib/conversation/openai"
	contribmeta "github.com/dapr/components-contrib/metadata"
	"github.com/dapr/dapr/pkg/messages"
	runtimev1pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/dapr/pkg/resiliency"
	"github.com/dapr/dapr/pkg/runtime/compstore"
	"github.com/dapr/kit/ptr"
)

func TestConverseAlpha2OpenAIToolMessageContent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content []*runtimev1pb.ConversationMessageContent
		want    string
	}{
		{
			name:    "single part",
			content: []*runtimev1pb.ConversationMessageContent{{Text: "first part"}},
			want:    "first part",
		},
		{
			name:    "multiple parts",
			content: []*runtimev1pb.ConversationMessageContent{{Text: "first part"}, {Text: "second part"}},
			want:    "first part\nsecond part",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read completion request: %v", err)
					return
				}
				requests <- body
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
			}))
			t.Cleanup(server.Close)

			component := openai.NewOpenAI(testLogger)
			require.NoError(t, component.Init(t.Context(), conversation.Metadata{
				Base: contribmeta.Base{Properties: map[string]string{
					"key":      "test-key",
					"endpoint": server.URL,
					"model":    "gpt-4o-mini",
				}},
			}))
			t.Cleanup(func() { require.NoError(t, component.Close()) })
			store := compstore.New()
			store.AddConversation("openai", component)
			api := &Universal{
				logger:     testLogger,
				resiliency: resiliency.New(nil),
				compStore:  store,
			}

			response, err := api.ConverseAlpha2(t.Context(), &runtimev1pb.ConversationRequestAlpha2{
				Name: "openai",
				Inputs: []*runtimev1pb.ConversationInputAlpha2{{
					Messages: []*runtimev1pb.ConversationMessage{
						{MessageTypes: &runtimev1pb.ConversationMessage_OfUser{
							OfUser: &runtimev1pb.ConversationMessageOfUser{
								Content: []*runtimev1pb.ConversationMessageContent{{Text: "look up the result"}},
							},
						}},
						{MessageTypes: &runtimev1pb.ConversationMessage_OfAssistant{
							OfAssistant: &runtimev1pb.ConversationMessageOfAssistant{
								ToolCalls: []*runtimev1pb.ConversationToolCalls{{
									Id: ptr.Of("call-1"),
									ToolTypes: &runtimev1pb.ConversationToolCalls_Function{
										Function: &runtimev1pb.ConversationToolCallsOfFunction{Name: "lookup", Arguments: "{}"},
									},
								}},
							},
						}},
						{MessageTypes: &runtimev1pb.ConversationMessage_OfTool{
							OfTool: &runtimev1pb.ConversationMessageOfTool{
								ToolId:  ptr.Of("call-1"),
								Name:    "lookup",
								Content: tc.content,
							},
						}},
					},
				}},
			})
			require.NoError(t, err, "outbound completion requests: %d", len(requests))
			require.Len(t, requests, 1)
			var request struct {
				Messages []map[string]any `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(<-requests, &request))
			require.Len(t, request.Messages, 3)
			require.Equal(t, "tool", request.Messages[2]["role"])
			require.Equal(t, "call-1", request.Messages[2]["tool_call_id"])
			require.Equal(t, tc.want, request.Messages[2]["content"])
			require.Len(t, response.GetOutputs(), 1)
			require.Len(t, response.GetOutputs()[0].GetChoices(), 1)
			require.Equal(t, "done", response.GetOutputs()[0].GetChoices()[0].GetMessage().GetContent())
		})
	}
}

func TestMapRoleToChatMessageType(t *testing.T) {
	testCases := []struct {
		input    string
		expected llms.ChatMessageType
	}{
		{"user", llms.ChatMessageTypeHuman},
		{"human", llms.ChatMessageTypeHuman},
		{"system", llms.ChatMessageTypeSystem},
		{"assistant", llms.ChatMessageTypeAI},
		{"ai", llms.ChatMessageTypeAI},
		{"tool", llms.ChatMessageTypeTool},
		{"function", llms.ChatMessageTypeFunction},
		{"generic", llms.ChatMessageTypeGeneric},
		{"", llms.ChatMessageTypeHuman},
		{"unknown", llms.ChatMessageTypeHuman},
	}

	for _, tc := range testCases {
		t.Run(tc.input, func(t *testing.T) {
			result := mapRoleToChatMessageType(tc.input)
			require.Equal(t, tc.expected, result)
		})
	}
}

// TestConverseAlpha2InvalidParams asserts that every ErrConversationInvalidParams
// branch returns an actionable message that includes the concrete reason and does
// not leak Go's %!(EXTRA ...) formatting sentinel. Passing an extra argument to a
// single-verb format template appended that sentinel to the caller-facing error.
func TestConverseAlpha2InvalidParams(t *testing.T) {
	const componentName = "test-echo"

	compStore := compstore.New()
	compStore.AddConversation(componentName, echo.NewEcho(testLogger))

	fakeAPI := &Universal{
		logger:     testLogger,
		resiliency: resiliency.New(nil),
		compStore:  compStore,
	}

	tests := map[string]struct {
		req            *runtimev1pb.ConversationRequestAlpha2
		expectedReason string
	}{
		"nil message type": {
			req: &runtimev1pb.ConversationRequestAlpha2{
				Name: componentName,
				Inputs: []*runtimev1pb.ConversationInputAlpha2{{
					Messages: []*runtimev1pb.ConversationMessage{{}},
				}},
			},
			expectedReason: "message type cannot be nil",
		},
		"nil tool types": {
			req: &runtimev1pb.ConversationRequestAlpha2{
				Name: componentName,
				Inputs: []*runtimev1pb.ConversationInputAlpha2{{
					Messages: []*runtimev1pb.ConversationMessage{{
						MessageTypes: &runtimev1pb.ConversationMessage_OfAssistant{
							OfAssistant: &runtimev1pb.ConversationMessageOfAssistant{
								ToolCalls: []*runtimev1pb.ConversationToolCalls{{}},
							},
						},
					}},
				}},
			},
			expectedReason: "tool types cannot be nil",
		},
		"tool choice required without tools": {
			req: &runtimev1pb.ConversationRequestAlpha2{
				Name:       componentName,
				ToolChoice: ptr.Of("required"),
				Inputs: []*runtimev1pb.ConversationInputAlpha2{{
					Messages: []*runtimev1pb.ConversationMessage{{
						MessageTypes: &runtimev1pb.ConversationMessage_OfUser{
							OfUser: &runtimev1pb.ConversationMessageOfUser{
								Content: []*runtimev1pb.ConversationMessageContent{{Text: "hello"}},
							},
						},
					}},
				}},
			},
			expectedReason: "tool choice must be 'auto', 'none', 'required', or a specific tool name matching the tools available to be used",
		},
		"tool choice name not found": {
			req: &runtimev1pb.ConversationRequestAlpha2{
				Name:       componentName,
				ToolChoice: ptr.Of("missing_tool"),
				Tools: []*runtimev1pb.ConversationTools{{
					ToolTypes: &runtimev1pb.ConversationTools_Function{
						Function: &runtimev1pb.ConversationToolsFunction{Name: "other_tool"},
					},
				}},
				Inputs: []*runtimev1pb.ConversationInputAlpha2{{
					Messages: []*runtimev1pb.ConversationMessage{{
						MessageTypes: &runtimev1pb.ConversationMessage_OfUser{
							OfUser: &runtimev1pb.ConversationMessageOfUser{
								Content: []*runtimev1pb.ConversationMessageContent{{Text: "hello"}},
							},
						},
					}},
				}},
			},
			expectedReason: "tool choice selected was not found. Must be 'auto', 'none', 'required', or a specific tool name matching the tools available to be used",
		},
		"empty reasoning effort": {
			req: &runtimev1pb.ConversationRequestAlpha2{
				Name:            componentName,
				ReasoningEffort: ptr.Of(""),
				Inputs: []*runtimev1pb.ConversationInputAlpha2{{
					Messages: []*runtimev1pb.ConversationMessage{{
						MessageTypes: &runtimev1pb.ConversationMessage_OfUser{
							OfUser: &runtimev1pb.ConversationMessageOfUser{
								Content: []*runtimev1pb.ConversationMessageContent{{Text: "hello"}},
							},
						},
					}},
				}},
			},
			expectedReason: "reasoning_effort must not be empty when set",
		},
		"whitespace-only reasoning effort": {
			req: &runtimev1pb.ConversationRequestAlpha2{
				Name:            componentName,
				ReasoningEffort: ptr.Of(" \t\n"),
				Inputs: []*runtimev1pb.ConversationInputAlpha2{{
					Messages: []*runtimev1pb.ConversationMessage{{
						MessageTypes: &runtimev1pb.ConversationMessage_OfUser{
							OfUser: &runtimev1pb.ConversationMessageOfUser{
								Content: []*runtimev1pb.ConversationMessageContent{{Text: "hello"}},
							},
						},
					}},
				}},
			},
			expectedReason: "reasoning_effort must not be empty when set",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := fakeAPI.ConverseAlpha2(t.Context(), tc.req)
			require.Error(t, err)
			require.ErrorIs(t, err, messages.ErrConversationInvalidParams)

			var apiErr messages.APIError
			require.ErrorAs(t, err, &apiErr)
			msg := apiErr.Message()
			require.NotContains(t, msg, "%!", "error message must not leak an fmt error verb such as %%!(EXTRA ...): %q", msg)
			require.Contains(t, msg, componentName)
			require.Contains(t, msg, tc.expectedReason)
		})
	}
}

// TestConverseAlpha2Reasoning asserts that the reasoning effort and the
// reasoning sent back on assistant messages reach the component, and that the
// reasoning the component returns reaches the caller, scrubbed like the content.
// The echo component reflects both inputs in the reasoning it returns.
func TestConverseAlpha2Reasoning(t *testing.T) {
	const componentName = "test-echo"

	compStore := compstore.New()
	compStore.AddConversation(componentName, echo.NewEcho(testLogger))

	fakeAPI := &Universal{
		logger:     testLogger,
		resiliency: resiliency.New(nil),
		compStore:  compStore,
	}

	user := &runtimev1pb.ConversationMessage{
		MessageTypes: &runtimev1pb.ConversationMessage_OfUser{
			OfUser: &runtimev1pb.ConversationMessageOfUser{
				Content: []*runtimev1pb.ConversationMessageContent{{Text: "hello"}},
			},
		},
	}
	assistantWithReasoning := func(reasoning string) *runtimev1pb.ConversationMessage {
		return &runtimev1pb.ConversationMessage{
			MessageTypes: &runtimev1pb.ConversationMessage_OfAssistant{
				OfAssistant: &runtimev1pb.ConversationMessageOfAssistant{
					Content:   []*runtimev1pb.ConversationMessageContent{{Text: "hi"}},
					Reasoning: ptr.Of(reasoning),
				},
			},
		}
	}

	tests := map[string]struct {
		effort         *string
		messages       []*runtimev1pb.ConversationMessage
		scrubInput     bool
		scrubOutput    bool
		expectedResult *string
	}{
		"no reasoning returns no reasoning": {
			messages:       []*runtimev1pb.ConversationMessage{user},
			expectedResult: nil,
		},
		"reasoning effort reaches the component": {
			effort:         ptr.Of("high"),
			messages:       []*runtimev1pb.ConversationMessage{user},
			expectedResult: ptr.Of("reasoning effort: high"),
		},
		"reasoning effort reaches the component trimmed": {
			effort:         ptr.Of(" high\n"),
			messages:       []*runtimev1pb.ConversationMessage{user},
			expectedResult: ptr.Of("reasoning effort: high"),
		},
		"reasoning on an assistant message reaches the component": {
			messages:       []*runtimev1pb.ConversationMessage{user, assistantWithReasoning("earlier thought")},
			expectedResult: ptr.Of("earlier thought"),
		},
		"empty reasoning on an assistant message is not sent": {
			messages:       []*runtimev1pb.ConversationMessage{user, assistantWithReasoning("")},
			expectedResult: nil,
		},
		"reasoning sent back is scrubbed when the input is": {
			messages:       []*runtimev1pb.ConversationMessage{user, assistantWithReasoning("my email is test@example.com")},
			scrubInput:     true,
			expectedResult: ptr.Of("my email is <EMAIL_ADDRESS>"),
		},
		"returned reasoning is scrubbed when the output is": {
			messages:       []*runtimev1pb.ConversationMessage{user, assistantWithReasoning("my email is test@example.com")},
			scrubOutput:    true,
			expectedResult: ptr.Of("my email is <EMAIL_ADDRESS>"),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			resp, err := fakeAPI.ConverseAlpha2(t.Context(), &runtimev1pb.ConversationRequestAlpha2{
				Name:            componentName,
				ReasoningEffort: tc.effort,
				ScrubPii:        ptr.Of(tc.scrubOutput),
				Inputs: []*runtimev1pb.ConversationInputAlpha2{{
					Messages: tc.messages,
					ScrubPii: ptr.Of(tc.scrubInput),
				}},
			})
			require.NoError(t, err)
			require.Len(t, resp.GetOutputs(), 1)
			require.Len(t, resp.GetOutputs()[0].GetChoices(), 1)

			message := resp.GetOutputs()[0].GetChoices()[0].GetMessage()
			require.Equal(t, tc.expectedResult, message.Reasoning)
			require.NotContains(t, message.GetContent(), "earlier thought", "reasoning must not leak into the content")
		})
	}
}

// captureConversation records the messages the conversation API hands to the
// component, and answers with a fixed reply.
type captureConversation struct {
	reply    string
	messages []llms.MessageContent
}

func (c *captureConversation) Init(context.Context, conversation.Metadata) error { return nil }

func (c *captureConversation) Converse(_ context.Context, req *conversation.Request) (*conversation.Response, error) {
	c.messages = *req.Message
	return &conversation.Response{Outputs: []conversation.Result{{
		StopReason: "stop",
		Choices:    []conversation.Choice{{FinishReason: "stop", Message: conversation.Message{Content: c.reply}}},
	}}}, nil
}

func (c *captureConversation) GetComponentMetadata() contribmeta.MetadataMap { return nil }

func (c *captureConversation) Close() error { return nil }

// TestConverseAlpha2ScrubPII verifies that every alpha2 message type is
// scrubbed when the input asks for it, and the returned content when the
// request does, and that nothing is scrubbed otherwise.
func TestConverseAlpha2ScrubPII(t *testing.T) {
	const (
		componentName = "test-capture"
		email         = "my email is test@example.com"
		scrubbedEmail = "my email is <EMAIL_ADDRESS>"
	)

	content := []*runtimev1pb.ConversationMessageContent{{Text: email}}
	inputs := []*runtimev1pb.ConversationMessage{
		{MessageTypes: &runtimev1pb.ConversationMessage_OfDeveloper{OfDeveloper: &runtimev1pb.ConversationMessageOfDeveloper{Content: content}}},
		{MessageTypes: &runtimev1pb.ConversationMessage_OfSystem{OfSystem: &runtimev1pb.ConversationMessageOfSystem{Content: content}}},
		{MessageTypes: &runtimev1pb.ConversationMessage_OfUser{OfUser: &runtimev1pb.ConversationMessageOfUser{Content: content}}},
		{MessageTypes: &runtimev1pb.ConversationMessage_OfAssistant{OfAssistant: &runtimev1pb.ConversationMessageOfAssistant{Content: content}}},
		{MessageTypes: &runtimev1pb.ConversationMessage_OfTool{OfTool: &runtimev1pb.ConversationMessageOfTool{ToolId: ptr.Of("call-1"), Name: "lookup", Content: content}}},
	}

	// textOf returns the text the component received for a message.
	textOf := func(t *testing.T, message llms.MessageContent) string {
		t.Helper()
		require.Len(t, message.Parts, 1)
		switch part := message.Parts[0].(type) {
		case llms.TextContent:
			return part.Text
		case llms.ToolCallResponse:
			return part.Content
		default:
			require.Failf(t, "unexpected part", "%T", part)
			return ""
		}
	}

	for _, tc := range []struct {
		name        string
		scrubInput  bool
		scrubOutput bool
		wantInput   string
		wantOutput  string
	}{
		{name: "no scrubbing", wantInput: email, wantOutput: email},
		{name: "input scrubbed", scrubInput: true, wantInput: scrubbedEmail, wantOutput: email},
		{name: "output scrubbed", scrubOutput: true, wantInput: email, wantOutput: scrubbedEmail},
		{name: "both scrubbed", scrubInput: true, scrubOutput: true, wantInput: scrubbedEmail, wantOutput: scrubbedEmail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			component := &captureConversation{reply: email}
			compStore := compstore.New()
			compStore.AddConversation(componentName, component)
			fakeAPI := &Universal{
				logger:     testLogger,
				resiliency: resiliency.New(nil),
				compStore:  compStore,
			}

			resp, err := fakeAPI.ConverseAlpha2(t.Context(), &runtimev1pb.ConversationRequestAlpha2{
				Name:     componentName,
				ScrubPii: ptr.Of(tc.scrubOutput),
				Inputs: []*runtimev1pb.ConversationInputAlpha2{{
					Messages: inputs,
					ScrubPii: ptr.Of(tc.scrubInput),
				}},
			})
			require.NoError(t, err)

			require.Len(t, component.messages, len(inputs))
			for i, message := range component.messages {
				require.Equal(t, tc.wantInput, textOf(t, message), "message %d (%s)", i, message.Role)
			}
			require.Len(t, resp.GetOutputs(), 1)
			require.Len(t, resp.GetOutputs()[0].GetChoices(), 1)
			require.Equal(t, tc.wantOutput, resp.GetOutputs()[0].GetChoices()[0].GetMessage().GetContent())
		})
	}
}
