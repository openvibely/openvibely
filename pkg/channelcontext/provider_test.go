package channelcontext_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	anthropic "github.com/openvibely/openvibely/pkg/anthropic_client"
	"github.com/openvibely/openvibely/pkg/channelcontext"
	gemini "github.com/openvibely/openvibely/pkg/gemini_client"
	openai "github.com/openvibely/openvibely/pkg/openai_client"
	"github.com/stretchr/testify/require"
)

// Each follow-up starts from the previous execution's durable exchange.
// Check both the visible history and the newly persisted messages.
func TestChannelContextProviderReplay(t *testing.T) {
	for _, provider := range []string{"anthropic", "anthropic-direct", "gemini", "completions", "responses", "responses-agentic"} {
		t.Run(provider, func(t *testing.T) {
			requests := make(chan string, 5)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				requests <- fmt.Sprint(body)
				w.Header().Set("Content-Type", "text/event-stream")
				var events []string
				switch provider {
				case "anthropic-direct":
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"model":"claude-sonnet-4-6","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"}`)
					return
				case "anthropic":
					events = []string{
						`{"type":"message_start","message":{"id":"m","model":"claude-sonnet-4-6"}}`,
						`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
						`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`,
						`{"type":"content_block_stop","index":0}`,
						`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`,
					}
				case "gemini":
					events = []string{`{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}]}`}
				case "completions":
					events = []string{`{"choices":[{"delta":{"content":"done"}}]}`, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`, `[DONE]`}
				case "responses-agentic":
					events = []string{`{"type":"response.output_text.delta","delta":"done"}`, `{"type":"response.completed","response":{"status":"completed","model":"gpt-4.1"}}`}
				case "responses":
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"model":"gpt-4.1","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}`)
					return
				}
				for _, event := range events {
					fmt.Fprintf(w, "data: %s\n\n", event)
				}
			}))
			defer server.Close()

			var send func(context.Context) string
			switch provider {
			case "anthropic", "anthropic-direct":
				old := anthropic.AnthropicAPIHost
				anthropic.AnthropicAPIHost = server.URL
				defer func() { anthropic.AnthropicAPIHost = old }()
				var history []anthropic.Message
				send = func(ctx context.Context) string {
					client := anthropic.NewWithAPIKey("fixture")
					client.History = history
					if provider == "anthropic-direct" {
						before := len(history)
						_, err := client.Send(ctx, "question", &anthropic.SendOptions{Model: "claude-sonnet-4-6"})
						require.NoError(t, err)
						history = client.History
						return fmt.Sprint(history[before:])
					}
					var saved []anthropic.Message
					_, err := client.SendAgentic(ctx, "question", &anthropic.AgenticOptions{Model: "claude-sonnet-4-6", SkipDefaultTools: true, OmitExecutionEnvironment: true,
						OnReplay: func(items []anthropic.Message) { saved = items }})
					require.NoError(t, err)
					history = append(history, saved...)
					return fmt.Sprint(saved)
				}
			case "gemini":
				var history []gemini.Content
				send = func(ctx context.Context) string {
					client := gemini.NewWithAPIKey("fixture")
					client.SetBaseURL(server.URL)
					client.SetHistory(history)
					_, err := client.Send(ctx, "question", &gemini.Options{Model: "gemini-3.8-flash", OmitExecutionEnvironment: true})
					require.NoError(t, err)
					saved := client.LastExchange()
					history = append(history, saved...)
					return fmt.Sprint(saved)
				}
			case "completions":
				var history []openai.CompletionsHistoryMessage
				send = func(ctx context.Context) string {
					client := openai.NewWithCompatibleAPIKey("fixture", server.URL+"/v1", "", "")
					client.SetCompletionsHistory(history)
					_, err := client.SendCompletions(ctx, "question", &openai.CompletionsOptions{OmitExecutionEnvironment: true})
					require.NoError(t, err)
					saved := client.LastCompletionsTranscript()
					history = append(history, saved...)
					return fmt.Sprint(saved)
				}
			case "responses", "responses-agentic":
				old := openai.OpenAIAPIBaseURL
				openai.OpenAIAPIBaseURL = server.URL
				defer func() { openai.OpenAIAPIBaseURL = old }()
				client := openai.NewWithCompatibleAPIKey("fixture", server.URL, "", "")
				send = func(ctx context.Context) string {
					before := len(client.History)
					var err error
					if provider == "responses-agentic" {
						var replay string
						_, err = client.SendAgentic(ctx, "question", &openai.AgenticOptions{Model: "gpt-4.1", OmitExecutionEnvironment: true, DisableTools: true,
							OnReplayChanged: func(_ context.Context, update openai.ResponsesReplayUpdate) error {
								replay = fmt.Sprint(update.Items)
								return nil
							},
						})
						require.NoError(t, err)
						require.Equal(t, strings.Count(fmt.Sprint(client.History[before:]), channelcontext.Marker), strings.Count(replay, channelcontext.Marker))
					} else {
						_, err = client.Send(ctx, "question", &openai.SendOptions{Model: "gpt-4.1"})
					}
					require.NoError(t, err)
					return fmt.Sprint(client.History[before:])
				}
			}
			initial := channelcontext.With(t.Context(), `{"origin":"email","execution_source":"email","automatic_reply":true}`)
			manual := channelcontext.With(t.Context(), `{"origin":"email","execution_source":"web","automatic_reply":false}`)
			for i, ctx := range []context.Context{channelcontext.With(t.Context(), ""), initial, initial, manual, manual} {
				saved := send(ctx)
				require.Len(t, requests, 1)
				wire := <-requests
				require.Equal(t, (i+1)/2, strings.Count(wire, channelcontext.Marker), "turn %d", i)
				require.Equal(t, i%2, strings.Count(saved, channelcontext.Marker), "turn %d", i)
				if i > 0 {
					require.Contains(t, wire, channelcontext.Text(ctx))
				}
			}
		})
	}
}
