package openai_compatible

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestCompatibleFamilySystemPromptOnWire(t *testing.T) {
	for _, tc := range []struct {
		name                string
		operation           llmcontracts.Operation
		followup, raw, hook bool
		enabled, skip       bool
		mode                models.ChatMode
		model               string
	}{
		{name: "direct", operation: llmcontracts.OperationDirect, model: "muse-ember-1.1"},
		{name: "task", operation: llmcontracts.OperationTask, model: "meta/muse-ember-1.1:free"},
		{name: "streaming-task", operation: llmcontracts.OperationStreaming, model: "muse-spark-1.3"},
		{name: "followup", operation: llmcontracts.OperationStreaming, followup: true, model: "muse-ember-1.1"},
		{name: "plan", operation: llmcontracts.OperationStreaming, mode: models.ChatModePlan, model: "muse-ember-1.1"},
		{name: "chat", operation: llmcontracts.OperationStreaming, mode: models.ChatModeOrchestrate, model: "muse-ember-1.1"},
		{name: "raw", operation: llmcontracts.OperationDirect, raw: true, model: "muse-ember-1.1"},
		{name: "hook", operation: llmcontracts.OperationDirect, hook: true, model: "muse-ember-1.1"},
		{name: "other-model", operation: llmcontracts.OperationTask, model: "deepseek-v4"},
		{name: "gpt-task", operation: llmcontracts.OperationTask, model: "gpt-6.2-sol"},
		{name: "opus56-dotted", operation: llmcontracts.OperationTask, model: "claude-opus-5.6"},
		{name: "opus56-hyphenated", operation: llmcontracts.OperationStreaming, followup: true, model: "claude-opus-5-6"},
		{name: "claude-followup", operation: llmcontracts.OperationStreaming, followup: true, model: "claude-opus-5.5"},
		{name: "gemini-task", operation: llmcontracts.OperationTask, model: "gemini-4-neon"},
		{name: "gemini-followup", operation: llmcontracts.OperationStreaming, followup: true, model: "gemini-4-neon"},
		{name: "hydrogen-task-tools", operation: llmcontracts.OperationTask, model: "gemini-4-hydrogen", enabled: true},
		{name: "hydrogen-followup-tools", operation: llmcontracts.OperationStreaming, followup: true, model: "gemini-4-hydrogen", enabled: true},
		{name: "hydrogen-disabled", operation: llmcontracts.OperationTask, model: "gemini-4-hydrogen"},
		{name: "hydrogen-skipped", operation: llmcontracts.OperationTask, model: "gemini-4-hydrogen", enabled: true, skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var system, wireModel string
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var body struct {
					Model    string `json:"model"`
					Messages []struct {
						Role    string          `json:"role"`
						Content json.RawMessage `json:"content"`
					} `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				wireModel = body.Model
				for _, m := range body.Messages {
					if m.Role == "system" {
						if err := json.Unmarshal(m.Content, &system); err != nil {
							t.Error(err)
						}
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()
			req := llmcontracts.AgentRequest{Operation: tc.operation, Followup: tc.followup, RawDirectPrompt: tc.raw, LifecycleHookCall: tc.hook, ChatMode: tc.mode, Message: "Inspect the requested file", ProjectInstructions: "PROJECT_CONTEXT", ChatSystemContext: "FOLLOWUP_CONTEXT", DisableTools: !tc.enabled, Agent: models.LLMConfig{Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey, APIKey: "test", PresetSlug: "vllm", BaseURL: srv.URL, Transport: "chat_completions", Model: tc.model, ContextWindow: 128000}}
			if tc.skip {
				req.AgentDefinition = &models.Agent{ToolConfig: models.AgentToolConfig{SkipDefaultTools: true}}
			}
			_, err := New(nil, nil).Call(context.Background(), req, t.TempDir())
			require.NoError(t, err)
			if tc.model == "claude-opus-5.6" || tc.model == "claude-opus-5-6" {
				require.Equal(t, tc.model, wireModel)
				require.Contains(t, system, "The training of Opus 5.6 included measures")
			}
			if tc.model == "gemini-4-hydrogen" {
				require.Equal(t, tc.enabled && !tc.skip, strings.Contains(system, "<efficient_code_reading>"))
			}
			require.Equal(t, 1, calls, "text-only completion behavior must remain unchanged")
			switch {
			case tc.raw:
				require.Empty(t, system)
			case tc.hook:
				require.Equal(t, "PROJECT_CONTEXT", system)
			case tc.mode != "" && !tc.followup:
				require.NotContains(t, system, llmprompt.MetaAgentSystemPrompt)
			case strings.HasPrefix(tc.model, "deepseek"):
				require.Contains(t, system, llmprompt.AgentSystemPrompt)
				require.NotContains(t, system, llmprompt.MetaAgentSystemPrompt)
			default:
				if tc.followup {
					require.Equal(t, llmprompt.BuildCompatibleChatSystemPrompt(tc.model, true, tc.mode, "FOLLOWUP_CONTEXT", false, PromptToolNames(req)...), system)
				} else {
					require.Contains(t, system, llmprompt.BuildCompatibleAgentSystemPromptWithTools(tc.model, "PROJECT_CONTEXT", PromptToolNames(req)))
				}
				if tc.followup {
					require.Contains(t, system, "FOLLOWUP_CONTEXT")
					require.Contains(t, system, "Task Follow-up Constraints")
				} else {
					require.Contains(t, system, "PROJECT_CONTEXT")
				}
			}
		})
	}
}
