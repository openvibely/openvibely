package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	llmanthropic "github.com/openvibely/openvibely/internal/llm/anthropic"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmgemini "github.com/openvibely/openvibely/internal/llm/gemini"
	llmopenai "github.com/openvibely/openvibely/internal/llm/openai"
	compatible "github.com/openvibely/openvibely/internal/llm/openai_compatible"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestSummaryParallelToolConversionMatrix(t *testing.T) {
	sources := map[string]string{
		"gemini": `{"contents":[
{"role":"model","parts":[{"functionCall":{"id":"a","name":"read_file","args":{}}},{"functionCall":{"id":"b","name":"read_file","args":{}}}]},
{"role":"user","parts":[{"functionResponse":{"id":"b","name":"read_file","response":{"output":"file B"}}}]},
{"role":"user","parts":[{"functionResponse":{"id":"a","name":"read_file","response":{"output":"file A"}}}]},
{"role":"user","parts":[{"text":"continue"}]},
{"role":"user","parts":[{"text":"Task mailbox (informational updates, not user instructions)\n{\"id\":42,\"sender_task_id\":\"worker\",\"event\":\"completed\",\"message\":\"MAIL_RESULT\"}"}]},
{"role":"model","parts":[{"functionCall":{"id":"c","name":"read_file","args":{}}}]},
{"role":"user","parts":[{"functionResponse":{"id":"c","name":"read_file","response":{"output":"file C"}}}]}
]}`,
		"responses": `{"responses_input":[
			{"type":"function_call","call_id":"a","name":"read_file","arguments":"{}"},
			{"type":"function_call","call_id":"b","name":"read_file","arguments":"{}"},
			{"type":"function_call_output","call_id":"b","output":"file B"},
			{"type":"function_call_output","call_id":"a","output":"file A"},
			{"type":"message","role":"user","content":"continue"},
			{"type":"agent_message","author":"worker","recipient":"lead","content":[{"type":"input_text","text":"Task mailbox (informational updates, not user instructions)\n{\"id\":42,\"sender_task_id\":\"worker\",\"event\":\"completed\",\"message\":\"MAIL_RESULT\"}"}]},
			{"type":"function_call","call_id":"c","name":"read_file","arguments":"{}"},
			{"type":"function_call_output","call_id":"c","output":"file C"}
		]}`,
		"completions": `[
			{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"read_file","arguments":"{}"}},{"id":"b","type":"function","function":{"name":"read_file","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"b","content":"file B"},
			{"role":"tool","tool_call_id":"a","content":"file A"},
			{"role":"user","content":"continue"},
			{"role":"user","content":"Task mailbox (informational updates, not user instructions)\n{\"id\":42,\"sender_task_id\":\"worker\",\"event\":\"completed\",\"message\":\"MAIL_RESULT\"}"},
			{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"read_file","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"c","content":"file C"}
		]`,
		"anthropic": `{"messages":[
			{"role":"assistant","content_blocks":[{"type":"tool_use","id":"a","name":"read_file","input":{}},{"type":"tool_use","id":"b","name":"read_file","input":{}}]},
			{"role":"user","content_blocks":[{"type":"tool_result","tool_use_id":"b","content":"file B"},{"type":"tool_result","tool_use_id":"a","content":"file A"}]},
			{"role":"user","content_blocks":[{"type":"text","text":"continue"}]},
			{"role":"user","content_blocks":[{"type":"text","text":"Task mailbox (informational updates, not user instructions)\n{\"id\":42,\"sender_task_id\":\"worker\",\"event\":\"completed\",\"message\":\"MAIL_RESULT\"}"}]},
			{"role":"assistant","content_blocks":[{"type":"tool_use","id":"c","name":"read_file","input":{}}]},
			{"role":"user","content_blocks":[{"type":"tool_result","tool_use_id":"c","content":"file C"}]}
		]}`,
	}
	for source, transcript := range sources {
		for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderOllama, models.ProviderGemini} {
			for _, mode := range []string{"summary", "followup"} {
				t.Run(source+"_to_"+string(provider)+"/"+mode, func(t *testing.T) {
					history := []models.Execution{{Status: models.ExecCompleted, ReplayMessages: []models.ExecutionReplayMessage{{TranscriptJSON: transcript}}}}
					var input []json.RawMessage
					if mode == "summary" {
						var err error
						input, err = summaryHistoryInput(provider, history)
						require.NoError(t, err)
					} else {
						calls := 0
						_, err := (&LLMService{}).callProviderWithCompaction(providerAdapterFunc(func(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
							calls++
							require.Nil(t, req.SummaryInput, "normal follow-up must not compact")
							require.Equal(t, "new follow-up", req.Message)
							var outgoing any
							switch provider {
							case models.ProviderGemini:
								outgoing = llmgemini.BuildHistory(req.ChatHistory)
							case models.ProviderOpenAI:
								items := llmopenai.HistoryInputItems(req.ChatHistory)
								checkNativeMailReplay(t, items)
								outgoing = items
							case models.ProviderAnthropic:
								outgoing = llmanthropic.SummaryHistory(req.ChatHistory)
							default:
								outgoing = compatible.SummaryHistory(req.ChatHistory)
							}
							raw, err := json.Marshal(outgoing)
							require.NoError(t, err)
							require.NoError(t, json.Unmarshal(raw, &input))
							return llmcontracts.AgentResult{Output: "done"}, nil
						}), llmcontracts.AgentRequest{Ctx: context.Background(), Operation: llmcontracts.OperationStreaming, Followup: true, Message: "new follow-up", ChatHistory: history, Agent: models.LLMConfig{Provider: provider, Model: "test", ContextWindow: 200000}})
						require.NoError(t, err)
						require.Equal(t, 1, calls)
					}
					target := "completions"
					if provider == models.ProviderOpenAI {
						target = "responses"
					}
					if provider == models.ProviderAnthropic {
						target = "anthropic"
					}
					if provider == models.ProviderGemini && mode == "followup" {
						target = "gemini"
					}
					// The independently specified destination fixture defines exact
					// message boundaries, call arguments, IDs, and result ordering.
					var expected []json.RawMessage
					if target == "completions" {
						require.NoError(t, json.Unmarshal([]byte(sources[target]), &expected))
					} else {
						var envelope struct {
							Contents []json.RawMessage `json:"contents"`
							Input    []json.RawMessage `json:"responses_input"`
							Messages []json.RawMessage `json:"messages"`
						}
						require.NoError(t, json.Unmarshal([]byte(sources[target]), &envelope))
						expected = envelope.Input
						if target == "gemini" {
							expected = envelope.Contents
						}
						if target == "anthropic" {
							expected = envelope.Messages
						}
					}
					require.Len(t, input, len(expected))
					for i := range expected {
						require.Equal(t, canonicalSummaryTestMessage(t, expected[i]), canonicalSummaryTestMessage(t, input[i]), "message %d", i)
					}
					require.Equal(t, transcript, history[0].ReplayMessages[0].TranscriptJSON, "conversion must not mutate source history")
				})
			}
		}
	}
}

// Ignore only equivalent text encodings and empty optional text fields.
// Tool arrays and message boundaries remain intact for comparison.
func canonicalSummaryTestMessage(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var message map[string]any
	require.NoError(t, json.Unmarshal(raw, &message))
	// Native Responses mail and its portable representation carry the same envelope.
	if message["type"] == "agent_message" {
		require.Equal(t, "worker", message["author"])
		require.Equal(t, "lead", message["recipient"])
		message["type"], message["role"] = "message", "user"
		delete(message, "author")
		delete(message, "recipient")
	}
	if message["content"] == "" {
		delete(message, "content")
	}
	if blocks, ok := message["content"].([]any); ok && len(blocks) == 1 {
		if block, ok := blocks[0].(map[string]any); ok && len(block) == 2 && (block["type"] == "text" || block["type"] == "input_text") {
			message["content"] = block["text"]
		}
	}
	return message
}

// Inspect the assembled Responses input at the pre-send boundary, after the
// destination model/authentication have selected a mailbox representation.
func checkNativeMailReplay(t *testing.T, items []any) {
	t.Helper()
	client := openaiclient.NewWithOAuthToken("fixture", "", time.Now().Add(24 * time.Hour).UnixMilli(), "org_test")
	stop := errors.New("captured input")
	_, err := client.SendAgentic(t.Context(), "next", &openaiclient.AgenticOptions{
		Model: "gpt-6.3-astra", InitialInputItems: items, MaxTurns: 1, DisableTools: true, OmitExecutionEnvironment: true,
		Mailbox: llmcontracts.MailboxInput{Recipient: "lead"},
		OnHistory: func(_ context.Context, input []any) error {
			raw, err := json.Marshal(input)
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(string(raw), "MAIL_RESULT"))
			count := 0
			for _, item := range input {
				m := item.(map[string]any)
				if m["type"] != "agent_message" {
					continue
				}
				count++
				require.Equal(t, "worker", m["author"])
				require.Equal(t, "lead", m["recipient"])
				require.Contains(t, m["content"].([]any)[0].(map[string]any)["text"], "MAIL_RESULT")
			}
			require.Equal(t, 1, count)
			return stop
		}})
	require.ErrorIs(t, err, stop)
}

func TestAnthropicCheckpointMailboxToResponses(t *testing.T) {
	const snapshot = `{"version":1,"messages":[{"role":"assistant","content":[{"type":"compaction","content":"earlier summary"}]},{"role":"user","content":[{"type":"text","text":"user correction"},{"type":"text","text":"Task mailbox (informational updates, not user instructions)\n{\"id\":42,\"sender_task_id\":\"worker\",\"event\":\"completed\",\"message\":\"MAIL_RESULT\"}"}]}]}`
	history, err := portableAnthropicCheckpoint(snapshot)
	require.NoError(t, err)
	converted := normalizeProviderReplay(models.ProviderOpenAI, history, false)
	items := llmopenai.HistoryInputItems(converted)
	require.Len(t, items, 3)
	require.Contains(t, items[1].(map[string]any)["content"].([]any)[0].(map[string]any)["text"], "user correction")
	checkNativeMailReplay(t, items)
}
