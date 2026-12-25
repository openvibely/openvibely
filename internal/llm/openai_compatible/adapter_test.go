package openai_compatible

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
	"github.com/stretchr/testify/require"
)

func TestMaxTokensErrorIsCategorized(t *testing.T) {
	if !llmcontracts.ErrorIs(errMaxTokens, llmcontracts.ErrorOutputTokenLimitReached) {
		t.Fatalf("errMaxTokens category missing: %v", errMaxTokens)
	}
}

func TestMain(m *testing.M) {
	_ = os.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	os.Exit(m.Run())
}

func TestAdapterCallDirectUsesConfiguredChatCompletionsEndpoint(t *testing.T) {
	var gotPath string
	var gotAuth string
	var gotTitle string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotTitle = r.Header.Get("X-Title")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2,\"total_tokens\":11,\"prompt_tokens_details\":{\"cached_tokens\":3}}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(nil, nil)
	res, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation: llmcontracts.OperationDirect,
		Message:   "Say hi",
		Agent: models.LLMConfig{
			Name:             "Compatible",
			Provider:         models.ProviderOpenAICompatible,
			AuthMethod:       models.AuthMethodAPIKey,
			Model:            "provider/model",
			APIKey:           "sk-compatible",
			BaseURL:          srv.URL + "/v1/",
			PresetSlug:       "vllm",
			Transport:        "chat_completions",
			ExtraHeadersJSON: `{"X-Title":"OpenVibely"}`,
			ExtraBodyJSON:    `{"provider":{"order":["nvidia"]},"model":"evil","stream":false}`,
		},
	}, ".")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer sk-compatible" {
		t.Fatalf("auth = %q", gotAuth)
	}
	if gotTitle != "OpenVibely" {
		t.Fatalf("X-Title = %q", gotTitle)
	}
	if _, ok := gotBody["input"]; ok {
		t.Fatalf("unexpected Responses input field: %#v", gotBody)
	}
	if gotBody["model"] != "provider/model" || gotBody["stream"] != true {
		t.Fatalf("unexpected body: %#v", gotBody)
	}
	if gotBody["temperature"] != float64(0) {
		t.Fatalf("temperature = %#v, want explicit 0", gotBody["temperature"])
	}
	if _, ok := gotBody["provider"].(map[string]any); !ok {
		t.Fatalf("expected allowed provider extra body, got %#v", gotBody["provider"])
	}
	tools, ok := gotBody["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatalf("expected default tools in compatible direct request, got %#v", gotBody["tools"])
	}
	if res.Output != "Hello" || res.Usage.InputTokens != 8 || res.Usage.OutputTokens != 2 || res.Usage.TotalTokens != 11 || res.Usage.CachedInputTokens != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestCompatibleTemperatureOmitsMoonshotKimiOnly(t *testing.T) {
	tests := []struct {
		name      string
		agent     models.LLMConfig
		wantOmit  bool
		wantValue float64
	}{
		{
			name:     "moonshot kimi",
			agent:    models.LLMConfig{PresetSlug: "moonshot", Model: "kimi-k2.5", Temperature: 0},
			wantOmit: true,
		},
		{
			name:  "moonshot non-kimi",
			agent: models.LLMConfig{PresetSlug: "moonshot", Model: "moonshot-v1-128k", Temperature: 0},
		},
		{
			name:  "glm explicit zero",
			agent: models.LLMConfig{PresetSlug: "zai", Model: "glm-5", Temperature: 0},
		},
		{
			name:     "custom kimi-compatible endpoint",
			agent:    models.LLMConfig{Model: "kimi-k2.6", Temperature: 0.2},
			wantOmit: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := compatibleTemperature(tt.agent)
			if math.IsNaN(got) != tt.wantOmit {
				t.Fatalf("compatibleTemperature() = %v, want omit %v", got, tt.wantOmit)
			}
			if !tt.wantOmit && got != tt.wantValue {
				t.Fatalf("compatibleTemperature() = %v, want %v", got, tt.wantValue)
			}
		})
	}
}

func TestAdapterKimiExtraBodyCannotRestoreTemperature(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(nil, nil)
	_, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation: llmcontracts.OperationDirect,
		Message:   "question",
		Agent: models.LLMConfig{
			Name:          "Kimi",
			Provider:      models.ProviderOpenAICompatible,
			AuthMethod:    models.AuthMethodAPIKey,
			Model:         "kimi-k2.6",
			APIKey:        "test-key",
			BaseURL:       srv.URL + "/v1/",
			PresetSlug:    "vllm",
			Transport:     "chat_completions",
			ExtraBodyJSON: `{"temperature":0,"custom":true}`,
		},
	}, ".")
	require.NoError(t, err)
	require.NotContains(t, gotBody, "temperature")
	require.Equal(t, true, gotBody["custom"])
}

func TestCompatibleRequestExtrasAddsKimiK3ReasoningEffort(t *testing.T) {
	_, body, err := compatibleRequestExtras(models.LLMConfig{
		Model:            "kimi-k3",
		ReasoningEffort:  "high",
		ExtraBodyJSON:    `{"reasoning_effort":"low","custom":true}`,
		ExtraHeadersJSON: "",
	})
	require.NoError(t, err)
	require.Equal(t, "high", body["reasoning_effort"])
	require.Equal(t, true, body["custom"])
}

func TestCompatibleRequestExtrasAddsGLM52ReasoningEffort(t *testing.T) {
	_, body, err := compatibleRequestExtras(models.LLMConfig{
		Model:            "glm-5.2",
		ReasoningEffort:  "minimal",
		ExtraBodyJSON:    `{"reasoning_effort":"high","custom":true}`,
		ExtraHeadersJSON: "",
	})
	require.NoError(t, err)
	require.Equal(t, "minimal", body["reasoning_effort"])
	require.Equal(t, true, body["custom"])
}

func TestCompatibleRequestExtrasEnablesKimiK26PreservedThinking(t *testing.T) {
	_, body, err := compatibleRequestExtras(models.LLMConfig{
		Model:         " KIMI-K2.6 ",
		ExtraBodyJSON: `{"thinking":{"custom":true}}`,
	})
	require.NoError(t, err)
	thinking, ok := body["thinking"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "enabled", thinking["type"])
	require.Equal(t, true, thinking["custom"])
	require.Equal(t, "all", thinking["keep"])
}

func TestCompatibleRequestExtrasPreservesDisabledKimiK26Thinking(t *testing.T) {
	_, body, err := compatibleRequestExtras(models.LLMConfig{
		Model:         "kimi-k2.6",
		ExtraBodyJSON: `{"thinking":{"type":"disabled","custom":true}}`,
	})
	require.NoError(t, err)
	thinking, ok := body["thinking"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "disabled", thinking["type"])
	require.Equal(t, true, thinking["custom"])
	require.NotContains(t, thinking, "keep")
}

func TestCompatibleRequestExtrasPreservesKimiK26KeepOptOut(t *testing.T) {
	_, body, err := compatibleRequestExtras(models.LLMConfig{
		Model:         "kimi-k2.6",
		ExtraBodyJSON: `{"thinking":{"type":"enabled","keep":null}}`,
	})
	require.NoError(t, err)
	thinking, ok := body["thinking"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "enabled", thinking["type"])
	require.Contains(t, thinking, "keep")
	require.Nil(t, thinking["keep"])
}

func TestAdapterCallDirectRawPromptOmitsOpenVibelySystemPrompt(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &gotBody); err != nil {
			t.Fatalf("unmarshal request body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Advice\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(nil, nil)
	res, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation:       llmcontracts.OperationDirect,
		Message:         "REFERENCE PROMPT",
		DisableTools:    true,
		RawDirectPrompt: true,
		WorkDir:         "/secret/workdir",
		Agent: models.LLMConfig{
			Name:       "Compatible",
			Provider:   models.ProviderOpenAICompatible,
			AuthMethod: models.AuthMethodAPIKey,
			Model:      "provider/model",
			APIKey:     "sk-compatible",
			BaseURL:    srv.URL + "/v1/",
			PresetSlug: "vllm",
			Transport:  "chat_completions",
		},
	}, "/secret/workdir")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if res.Output != "Advice" {
		t.Fatalf("output = %q", res.Output)
	}
	messages, ok := gotBody["messages"].([]any)
	if !ok || len(messages) != 1 {
		t.Fatalf("messages = %#v", gotBody["messages"])
	}
	msg, _ := messages[0].(map[string]any)
	if msg["role"] != "user" || msg["content"] != "REFERENCE PROMPT" {
		t.Fatalf("message = %#v", msg)
	}
	if _, ok := gotBody["tools"]; ok {
		t.Fatalf("raw direct request should omit tools, got %#v", gotBody["tools"])
	}
	if strings.Contains(fmt.Sprint(gotBody), "OpenVibely") || strings.Contains(fmt.Sprint(gotBody), "/secret/workdir") {
		t.Fatalf("raw direct payload contains OpenVibely/workdir framing: %#v", gotBody)
	}
}

func TestAdapterChatWithRuntimeActionsUsesToolModeSystemPrompt(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Task created.\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	ctx := llmcontracts.WithRuntimeTools(context.Background(), &llmcontracts.RuntimeTools{
		Definitions: []llmcontracts.RuntimeToolDefinition{
			{Name: "request_user_input", Description: "ask the user", Parameters: json.RawMessage(`{"type":"object"}`), Access: llmcontracts.RuntimeToolAccessWrite},
			{Name: "create_task", Description: "create a task", Parameters: json.RawMessage(`{"type":"object"}`), Access: llmcontracts.RuntimeToolAccessWrite},
		},
	})
	adapter := New(nil, nil)
	_, err := adapter.Call(ctx, llmcontracts.AgentRequest{
		Ctx: ctx, Operation: llmcontracts.OperationStreaming, Message: "Create a task", ChatMode: models.ChatModeOrchestrate,
		Agent: models.LLMConfig{
			Name: "Compatible", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
			Model: "provider/model", APIKey: "sk-compatible", BaseURL: srv.URL + "/v1/", PresetSlug: "vllm", Transport: "chat_completions",
		},
	}, ".")
	require.NoError(t, err)

	messages, ok := gotBody["messages"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, messages)
	system, ok := messages[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "system", system["role"])
	content, _ := system["content"].(string)
	require.Contains(t, content, llmprompt.ChatActionToolModeInstructions)
	require.NotContains(t, content, "Available action tools")
	require.Contains(t, content, "replace that response with a request_user_input tool call")
	require.Contains(t, content, "recommended/default answer")
	require.Contains(t, content, `Do not add a generic per-question "move forward" option`)
	require.Contains(t, content, `separate "Recommended and move forward" control`)
	require.Contains(t, content, "do not assume, preselect, or answer any option on the user's behalf")
	require.Contains(t, content, "which model/agent should run it")
	require.Contains(t, content, "whether to assign a persistent goal")
	require.Contains(t, content, "whether/how to create the task with sensible defaults")
	require.Contains(t, content, "Each of those questions MUST put the recommended/default option first")
	require.Contains(t, content, "choose the global recommended shortcut")
	require.NotContains(t, content, "The ONLY way to create a task is by outputting a [CREATE_TASK] block")
	tools := gotBody["tools"]
	require.Contains(t, strings.ToLower(fmt.Sprint(tools)), "request_user_input")
	require.Contains(t, strings.ToLower(fmt.Sprint(tools)), "create_task")
}

func TestAdapterChatWithoutRuntimeActionsAddsNoActionNote(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(nil, nil)
	_, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation: llmcontracts.OperationStreaming, Message: "Create a task", ChatMode: models.ChatModeOrchestrate,
		Agent: models.LLMConfig{
			Name: "Compatible", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
			Model: "provider/model", APIKey: "sk-compatible", BaseURL: srv.URL + "/v1/", PresetSlug: "vllm", Transport: "chat_completions",
		},
	}, ".")
	require.NoError(t, err)

	messages, ok := gotBody["messages"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, messages)
	system, ok := messages[0].(map[string]any)
	require.True(t, ok)
	content, _ := system["content"].(string)
	require.NotContains(t, content, "Runtime actions are unavailable")
	require.NotContains(t, content, "[CREATE_TASK]")
	require.NotContains(t, content, llmprompt.ChatActionToolModeInstructions)
}

func TestAdapterTaskFollowupWithoutRuntimeActionsKeepsCodingTools(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(nil, nil)
	_, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation: llmcontracts.OperationStreaming, Message: "Create a follow-up task", Followup: true, ChatMode: models.ChatModeOrchestrate,
		Agent: models.LLMConfig{
			Name: "Compatible", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
			Model: "provider/model", APIKey: "sk-compatible", BaseURL: srv.URL + "/v1/", PresetSlug: "vllm", Transport: "chat_completions",
		},
	}, ".")
	require.NoError(t, err)

	messages, ok := gotBody["messages"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, messages)
	system, ok := messages[0].(map[string]any)
	require.True(t, ok)
	content, _ := system["content"].(string)
	require.NotContains(t, content, "Runtime actions are unavailable")
	require.NotContains(t, content, "[CREATE_TASK]")
	require.NotContains(t, content, llmprompt.ChatActionToolModeInstructions)
}

func TestAdapterPlanWithoutRuntimeActionsRemainsReadOnlyWithoutActionMode(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(nil, nil)
	_, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation: llmcontracts.OperationStreaming, Message: "Plan a task", ChatMode: models.ChatModePlan,
		Agent: models.LLMConfig{
			Name: "Compatible", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
			Model: "provider/model", APIKey: "sk-compatible", BaseURL: srv.URL + "/v1/", PresetSlug: "vllm", Transport: "chat_completions",
		},
	}, ".")
	require.NoError(t, err)

	messages, ok := gotBody["messages"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, messages)
	system, ok := messages[0].(map[string]any)
	require.True(t, ok)
	content, _ := system["content"].(string)
	require.Contains(t, content, "PLAN MODE (read-only)")
	require.NotContains(t, content, "Runtime actions are unavailable")
	require.NotContains(t, content, llmprompt.ChatActionToolModeInstructions)
}

func TestAdapterTaskWithRuntimeActionsOmitsToolNote(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Task complete.\\n[STATUS: SUCCESS]\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	ctx := llmcontracts.WithRuntimeTools(context.Background(), &llmcontracts.RuntimeTools{
		Definitions: []llmcontracts.RuntimeToolDefinition{{
			Name: "create_task", Description: "create a task", Parameters: json.RawMessage(`{"type":"object"}`), Access: llmcontracts.RuntimeToolAccessWrite,
		}},
	})
	adapter := New(nil, nil)
	_, err := adapter.Call(ctx, llmcontracts.AgentRequest{
		Ctx: ctx, Operation: llmcontracts.OperationTask, Message: "Investigate the issue",
		Agent: models.LLMConfig{
			Name: "Compatible", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
			Model: "provider/model", APIKey: "sk-compatible", BaseURL: srv.URL + "/v1/", PresetSlug: "vllm", Transport: "chat_completions",
		},
	}, ".")
	require.NoError(t, err)

	messages, ok := gotBody["messages"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, messages)
	user, ok := messages[len(messages)-1].(map[string]any)
	require.True(t, ok)
	content, _ := user["content"].(string)
	require.NotContains(t, content, "create_task")
	require.NotContains(t, content, "Runtime actions are unavailable")
	require.NotContains(t, content, "TASK OUTCOME STATUS")
	system, ok := messages[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "system", system["role"])
	require.Contains(t, system["content"], "If you recovered and completed the requested outcome, report success")
	require.NotContains(t, content, "If a command failed, a script returned non-zero")
	require.NotContains(t, content, "This is the ONLY way to create a task")
	require.NotContains(t, content, "To create a task, output this format")
}

func TestAdapterTaskAgentDefinitionRestrictsAdvertisedAndExecutedTools(t *testing.T) {
	requests := 0
	var firstBody map[string]any
	var secondBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if requests == 1 {
			firstBody = body
		} else {
			secondBody = body
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			_, _ = w.Write([]byte(
				"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_bash\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"touch denied\\\"}\"}}]}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Denied.\\n[STATUS: SUCCESS]\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	workDir := t.TempDir()
	adapter := New(nil, nil)
	_, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation: llmcontracts.OperationTask,
		Message:   "Resolve files only",
		Agent: models.LLMConfig{
			Name: "Compatible", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
			Model: "provider/model", APIKey: "sk-compatible", BaseURL: srv.URL + "/v1/", PresetSlug: "vllm", Transport: "chat_completions",
		},
		AgentDefinition: &models.Agent{Name: "Restricted", Tools: []string{"Read", "Write", "Edit"}},
	}, workDir)
	require.NoError(t, err)
	require.Equal(t, 2, requests)

	var advertised []string
	for _, raw := range firstBody["tools"].([]any) {
		tool := raw.(map[string]any)
		fn := tool["function"].(map[string]any)
		advertised = append(advertised, fn["name"].(string))
	}
	require.ElementsMatch(t, []string{"read_file", "write_file", "edit_file"}, advertised)
	messages := secondBody["messages"].([]any)
	toolResult := messages[len(messages)-1].(map[string]any)
	require.Equal(t, "tool", toolResult["role"])
	require.Contains(t, toolResult["content"], "tool bash is not allowed by this agent")
	_, statErr := os.Stat(filepath.Join(workDir, "denied"))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestAdapterTaskWithoutRuntimeActionsDoesNotAdvertiseLegacyMutationMarkers(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Task complete.\\n[STATUS: SUCCESS]\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(nil, nil)
	_, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation: llmcontracts.OperationTask, Message: "Investigate the issue",
		Agent: models.LLMConfig{
			Name: "Compatible", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
			Model: "provider/model", APIKey: "sk-compatible", BaseURL: srv.URL + "/v1/", PresetSlug: "vllm", Transport: "chat_completions",
		},
	}, ".")
	require.NoError(t, err)

	messages, ok := gotBody["messages"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, messages)
	user, ok := messages[len(messages)-1].(map[string]any)
	require.True(t, ok)
	content, _ := user["content"].(string)
	require.NotContains(t, content, "Runtime actions are unavailable")
	require.NotContains(t, content, "[CREATE_TASK]")
	require.NotContains(t, content, llmprompt.ChatActionToolModeInstructions)
}

func TestAdapterToolCallReplaysToolResult(t *testing.T) {
	requests := 0
	var secondMessages []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		_ = json.Unmarshal(body, &reqBody)
		if requests == 2 {
			secondMessages, _ = reqBody["messages"].([]any)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			_, _ = w.Write([]byte(
				"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"Need memory.\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"memory_view\",\"arguments\":\"{\\\"handle\\\":\"}}]}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"usage.md\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Read it.\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	ctx := llmcontracts.WithRuntimeTools(context.Background(), &llmcontracts.RuntimeTools{
		Definitions: []llmcontracts.RuntimeToolDefinition{{Name: "memory_view", Description: "read memory", Parameters: json.RawMessage(`{"type":"object"}`), Access: llmcontracts.RuntimeToolAccessRead}},
		Executor: func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
			if name != "memory_view" {
				t.Fatalf("unexpected tool name %q", name)
			}
			return "memory contents", true, false, nil
		},
	})

	adapter := New(nil, nil)
	res, err := adapter.Call(ctx, llmcontracts.AgentRequest{
		Ctx:       ctx,
		Operation: llmcontracts.OperationDirect,
		Message:   "Use memory",
		Agent: models.LLMConfig{
			Name:       "Compatible",
			Provider:   models.ProviderOpenAICompatible,
			AuthMethod: models.AuthMethodAPIKey,
			Model:      "provider/model",
			APIKey:     "sk-compatible",
			BaseURL:    srv.URL + "/v1/",
			PresetSlug: "vllm",
			Transport:  "chat_completions",
		},
	}, ".")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if res.Output != "Read it." {
		t.Fatalf("output = %q", res.Output)
	}
	foundToolMessage := false
	foundReasoningMessage := false
	for _, raw := range secondMessages {
		msg, _ := raw.(map[string]any)
		if msg["role"] == "tool" && msg["tool_call_id"] == "call_1" && msg["content"] == "memory contents" {
			foundToolMessage = true
		}
		if msg["role"] == "assistant" && msg["reasoning_content"] == "Need memory." {
			foundReasoningMessage = true
		}
	}
	if !foundToolMessage {
		t.Fatalf("tool result message not replayed: %#v", secondMessages)
	}
	if !foundReasoningMessage {
		t.Fatalf("assistant reasoning content not replayed: %#v", secondMessages)
	}
}

func TestChatStreamingSeparatesToolOutputFromAssistantText(t *testing.T) {
	testStreamingToolRoundtrip(t, "provider/model", "vllm", "reasoning_content", "")
}

func TestGigaChat4StreamingToolRoundtrip(t *testing.T) {
	for _, model := range []string{"ai-sage/GigaChat4-37B-A4B", "ai-sage/GigaChat4-708B-A41B"} {
		for _, preset := range []string{"vllm", "sglang"} {
			for _, mode := range []string{"instant", "reasoning"} {
				t.Run(model+"/"+preset+"/"+mode, func(t *testing.T) {
					field := "reasoning_content"
					if preset == "vllm" {
						field = "reasoning"
					}
					testStreamingToolRoundtrip(t, model, preset, field, mode)
				})
			}
		}
	}
}

func testStreamingToolRoundtrip(t *testing.T, model, preset, reasoningField, mode string) {
	requests := 0
	var secondMessages []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		require.NoError(t, json.Unmarshal(body, &reqBody))
		require.Equal(t, "/v1/chat/completions", r.URL.Path)
		if mode != "" {
			require.NotContains(t, reqBody, "reasoning_effort")
			require.Equal(t, map[string]any{"reasoning": mode == "reasoning", "custom": "preserved"}, reqBody["chat_template_kwargs"])
			require.Equal(t, 0.9, reqBody["top_p"])
		}
		if requests == 2 {
			secondMessages, _ = reqBody["messages"].([]any)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			_, _ = w.Write([]byte(
				"data: {\"choices\":[{\"delta\":{\"" + reasoningField + "\":\"Need memory.\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"memory_view\",\"arguments\":\"{\\\"handle\\\":\"}}]}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"usage.md\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"Final thought.\",\"content\":\"Read it. The literal marker is [Tool example done].\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	ctx := llmcontracts.WithRuntimeTools(context.Background(), &llmcontracts.RuntimeTools{
		Definitions: []llmcontracts.RuntimeToolDefinition{{Name: "memory_view", Description: "read memory", Parameters: json.RawMessage(`{"type":"object"}`), Access: llmcontracts.RuntimeToolAccessRead}},
		Executor: func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
			if name != "memory_view" {
				t.Fatalf("unexpected tool name %q", name)
			}
			return "memory contents", true, false, nil
		},
	})

	adapter := New(nil, nil)
	res, err := adapter.Call(ctx, llmcontracts.AgentRequest{
		Ctx:       ctx,
		Operation: llmcontracts.OperationStreaming,
		Followup:  true,
		Message:   "Use memory",
		Agent: models.LLMConfig{
			Name:            "Compatible",
			Provider:        models.ProviderOpenAICompatible,
			AuthMethod:      models.AuthMethodAPIKey,
			Model:           model,
			ReasoningEffort: mode,
			ExtraBodyJSON:   `{"top_p":0.9,"reasoning_effort":"high","chat_template_kwargs":{"custom":"preserved","reasoning":false}}`,
			APIKey:          "sk-compatible",
			BaseURL:         srv.URL + "/v1/",
			PresetSlug:      preset,
			Transport:       "chat_completions",
		},
	}, ".")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	require.Contains(t, res.Output, "Read it. The literal marker is [Tool example done].")
	require.Contains(t, res.Output, "memory contents")
	require.Contains(t, res.Output, "[Using tool:")
	require.Equal(t, "Read it. The literal marker is [Tool example done].", res.TextOnlyOutput)
	require.NotContains(t, res.TextOnlyOutput, "Need memory.")
	require.NotContains(t, res.TextOnlyOutput, "Final thought.")
	foundToolMessage := false
	foundReasoningMessage := false
	for _, raw := range secondMessages {
		msg, _ := raw.(map[string]any)
		if msg["role"] == "tool" && msg["tool_call_id"] == "call_1" && msg["content"] == "memory contents" {
			foundToolMessage = true
		}
		if msg["role"] == "assistant" && msg["reasoning_content"] == "Need memory." {
			foundReasoningMessage = true
		}
	}
	if !foundToolMessage {
		t.Fatalf("tool result message not replayed: %#v", secondMessages)
	}
	if !foundReasoningMessage {
		t.Fatalf("assistant reasoning content not replayed: %#v", secondMessages)
	}
}

func TestBuildClientHistoryPreservesReasoningContent(t *testing.T) {
	executions := []models.Execution{{
		PromptSent:       "question",
		Output:           "answer",
		ReasoningContent: "private thought",
		Status:           models.ExecCompleted,
	}}

	kimiHistory := buildClientHistory(executions)
	require.Len(t, kimiHistory, 2)
	require.Equal(t, "assistant", kimiHistory[1].Role)
	require.Equal(t, "answer", kimiHistory[1].Content)
	require.Equal(t, "private thought", kimiHistory[1].ReasoningContent)

	otherHistory := buildClientHistory(executions)
	require.Len(t, otherHistory, 2)
	require.Equal(t, "private thought", otherHistory[1].ReasoningContent)
}

func TestReasoningReplayForAllCompatibleModels(t *testing.T) {
	for _, model := range []string{"kimi-k3", "glm-5", "deepseek-reasoner", "custom-model"} {
		historyPrepared, err := New(nil, nil).prepareClientHistory(context.Background(), models.LLMConfig{Model: model}, []models.Execution{{Output: "answer", ReasoningContent: "original reasoning", Status: models.ExecCompleted}})
		require.NoError(t, err)
		history := historyPrepared[0].DecodedMessages()
		require.Equal(t, "original reasoning", history[0].ReasoningContent)
	}
}

func TestEnsureFreshOAuthKeepsOpaqueTokenWithUnknownExpiry(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	configRepo := storeEnv.Stores.LLMConfigs
	agent := &models.LLMConfig{
		Name:             "Opaque custom OAuth",
		Provider:         models.ProviderOpenAICompatible,
		AuthMethod:       models.AuthMethodOAuth,
		Model:            "premium",
		BaseURL:          "https://api.example.test/v1",
		OAuthAccessToken: "opaque-token",
		OAuthExpiresAt:   0,
	}
	require.NoError(t, configRepo.Create(ctx, agent))

	adapter := NewWithConfigRepo(configRepo, nil, nil)
	fresh, err := adapter.ensureFreshOAuth(ctx, *agent, false, "")
	require.NoError(t, err)
	require.Equal(t, "opaque-token", fresh.OAuthAccessToken)
	require.Zero(t, fresh.OAuthExpiresAt)
}

func TestOAuthRequestRejectsConfigurationChangedAfterClientCreation(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	configRepo := storeEnv.Stores.LLMConfigs
	agent := &models.LLMConfig{
		Name:             "Revision guarded OAuth",
		Provider:         models.ProviderOpenAICompatible,
		AuthMethod:       models.AuthMethodOAuth,
		Model:            "premium",
		BaseURL:          "https://api.example.test/v1",
		OAuthAccessToken: "opaque-token",
		CustomAuthConfigJSON: `{
			"enabled": true,
			"access_token_header": "X-Auth-Token",
			"authorization_mode": "raw"
		}`,
	}
	require.NoError(t, configRepo.Create(ctx, agent))

	adapter := NewWithConfigRepo(configRepo, nil, nil)
	_, finalize, err := adapter.client(ctx, *agent)
	require.NoError(t, err)

	current, err := configRepo.GetByID(ctx, agent.ID)
	require.NoError(t, err)
	current.Name = "Edited while request was queued"
	require.NoError(t, configRepo.Update(ctx, current))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, agent.BaseURL+"/chat/completions", strings.NewReader(`{}`))
	require.NoError(t, err)
	err = finalize(req, []byte(`{}`))
	require.ErrorContains(t, err, "configuration changed")
	require.Empty(t, req.Header.Get("X-Auth-Token"), "stale request received OAuth credentials")
}

func TestOAuthInferenceUsesOnlyConfiguredAccessTokenHeader(t *testing.T) {
	var authorization, customToken string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		customToken = r.Header.Get("X-Auth-Token")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer server.Close()

	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	configRepo := storeEnv.Stores.LLMConfigs
	agent := &models.LLMConfig{
		Name:             "Custom token header",
		Provider:         models.ProviderOpenAICompatible,
		AuthMethod:       models.AuthMethodOAuth,
		Model:            "premium",
		BaseURL:          server.URL + "/v1",
		PresetSlug:       "vllm",
		Transport:        "chat_completions",
		OAuthAccessToken: "opaque-token",
		CustomAuthConfigJSON: `{
			"enabled": true,
			"access_token_header": "X-Auth-Token",
			"access_token_prefix": "Token "
		}`,
	}
	require.NoError(t, configRepo.Create(ctx, agent))

	adapter := NewWithConfigRepo(configRepo, nil, nil)
	_, err := adapter.Call(ctx, llmcontracts.AgentRequest{
		Operation: llmcontracts.OperationDirect,
		Message:   "hello",
		Agent:     *agent,
	}, ".")
	require.NoError(t, err)
	require.Empty(t, authorization)
	require.Equal(t, "Token opaque-token", customToken)
}

func TestPrepareClientHistoryUsesSuppliedReasoning(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	taskRepo := storeEnv.Stores.Tasks
	agentRepo := storeEnv.Stores.LLMConfigs
	execRepo := storeEnv.Stores.Executions

	task := &models.Task{
		ProjectID: "default",
		Title:     "Reasoning history",
		Category:  models.CategoryChat,
		Status:    models.StatusPending,
		Prompt:    "question",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	agent, err := agentRepo.GetDefault(ctx)
	require.NoError(t, err)
	execution := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "question",
	}
	require.NoError(t, execRepo.Create(ctx, execution))
	require.NoError(t, execRepo.Complete(ctx, execution.ID, models.ExecCompleted, "answer", "", 0, 0))
	require.NoError(t, execRepo.ReplaceReasoningReplay(ctx, execution.ID, "private thought", nil))

	lightHistory, err := execRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, lightHistory, 1)
	require.Empty(t, lightHistory[0].ReasoningContent)
	lightHistory[0].ReasoningContent = "private thought"

	adapter := New(execRepo, nil)
	kimiHistoryPrepared, err := adapter.prepareClientHistory(ctx, models.LLMConfig{Model: "kimi-k3"}, lightHistory)
	require.NoError(t, err)
	kimiHistory := kimiHistoryPrepared[0].DecodedMessages()
	require.Len(t, kimiHistory, 2)
	require.Equal(t, "private thought", kimiHistory[1].ReasoningContent)

	glmHistoryPrepared, err := adapter.prepareClientHistory(ctx, models.LLMConfig{Model: "glm-5"}, lightHistory)
	require.NoError(t, err)
	glmHistory := glmHistoryPrepared[0].DecodedMessages()
	require.Len(t, glmHistory, 2)
	require.Equal(t, "private thought", glmHistory[1].ReasoningContent)
}

func TestPrepareClientHistoryPreservesSteeringMessageBoundaries(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	taskRepo := storeEnv.Stores.Tasks
	agentRepo := storeEnv.Stores.LLMConfigs
	execRepo := storeEnv.Stores.Executions

	task := &models.Task{
		ProjectID: "default",
		Title:     "Steering replay history",
		Category:  models.CategoryChat,
		Status:    models.StatusPending,
		Prompt:    "first question",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	agent, err := agentRepo.GetDefault(ctx)
	require.NoError(t, err)
	execution := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "first question",
	}
	require.NoError(t, execRepo.Create(ctx, execution))
	require.NoError(t, execRepo.Complete(ctx, execution.ID, models.ExecCompleted, "first answersecond answer", "", 0, 0))
	require.NoError(t, execRepo.ReplaceReasoningReplay(ctx, execution.ID, "first thoughtsecond thought", []models.ExecutionReplayMessage{
		{
			UserContent:      "first question",
			AssistantContent: "first answer",
			ReasoningContent: "first thought",
		},
		{
			UserContent:      "steer",
			AssistantContent: "second answer",
			ReasoningContent: "second thought",
		},
	}))

	lightHistory, err := execRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	replay, err := execRepo.ReplayMessagesByExecutionIDs(ctx, []string{execution.ID})
	require.NoError(t, err)
	lightHistory[0].ReplayMessages = replay[execution.ID]
	adapter := New(execRepo, nil)

	kimiHistoryPrepared, err := adapter.prepareClientHistory(ctx, models.LLMConfig{Model: "kimi-k3"}, lightHistory)
	require.NoError(t, err)
	kimiHistory := kimiHistoryPrepared[0].DecodedMessages()
	require.Equal(t, []openaiclient.CompletionsHistoryMessage{
		{Role: "user", Content: "first question"},
		{Role: "assistant", Content: "first answer", ReasoningContent: "first thought"},
		{Role: "user", Content: "steer"},
		{Role: "assistant", Content: "second answer", ReasoningContent: "second thought"},
	}, kimiHistory)

	glmHistoryPrepared, err := adapter.prepareClientHistory(ctx, models.LLMConfig{Model: "glm-5"}, lightHistory)
	require.NoError(t, err)
	glmHistory := glmHistoryPrepared[0].DecodedMessages()
	require.Equal(t, []openaiclient.CompletionsHistoryMessage{
		{Role: "user", Content: "first question"},
		{Role: "assistant", Content: "first answer", ReasoningContent: "first thought"},
		{Role: "user", Content: "steer"},
		{Role: "assistant", Content: "second answer", ReasoningContent: "second thought"},
	}, glmHistory)
}

func TestPrepareClientHistoryPreservesToolTranscript(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	taskRepo := storeEnv.Stores.Tasks
	agentRepo := storeEnv.Stores.LLMConfigs
	execRepo := storeEnv.Stores.Executions

	task := &models.Task{
		ProjectID: "default",
		Title:     "Tool replay history",
		Category:  models.CategoryChat,
		Status:    models.StatusPending,
		Prompt:    "question",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	agent, err := agentRepo.GetDefault(ctx)
	require.NoError(t, err)
	execution := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "question",
	}
	require.NoError(t, execRepo.Create(ctx, execution))
	require.NoError(t, execRepo.Complete(ctx, execution.ID, models.ExecCompleted, "answer", "", 0, 0))

	var toolCall openaiclient.CompletionsToolCall
	toolCall.ID = "call_1"
	toolCall.Type = "function"
	toolCall.Function.Name = "lookup"
	toolCall.Function.Arguments = `{"key":"value"}`
	want := []openaiclient.CompletionsHistoryMessage{
		{Role: "user", Content: "question"},
		{Role: "assistant", ReasoningContent: "tool thought", ToolCalls: []openaiclient.CompletionsToolCall{toolCall}},
		{Role: "tool", Content: "tool result", ToolCallID: "call_1"},
		{Role: "assistant", Content: "answer", ReasoningContent: "final thought"},
	}
	transcriptJSON, err := json.Marshal(want)
	require.NoError(t, err)
	require.NoError(t, execRepo.ReplaceReasoningReplay(ctx, execution.ID, "tool thoughtfinal thought", []models.ExecutionReplayMessage{{
		ReasoningContent: "tool thoughtfinal thought",
		TranscriptJSON:   string(transcriptJSON),
	}}))

	lightHistory, err := execRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	replay, err := execRepo.ReplayMessagesByExecutionIDs(ctx, []string{execution.ID})
	require.NoError(t, err)
	lightHistory[0].ReplayMessages = replay[execution.ID]
	adapter := New(execRepo, nil)
	gotPrepared, err := adapter.prepareClientHistory(ctx, models.LLMConfig{Model: "kimi-k3"}, lightHistory)
	require.NoError(t, err)
	got := gotPrepared[0].DecodedMessages()
	require.Equal(t, want, got)
}

func TestPersistReasoningContentClearsStaleReasoning(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	taskRepo := storeEnv.Stores.Tasks
	agentRepo := storeEnv.Stores.LLMConfigs
	execRepo := storeEnv.Stores.Executions

	task := &models.Task{
		ProjectID: "default",
		Title:     "Clear stale reasoning",
		Category:  models.CategoryChat,
		Status:    models.StatusPending,
		Prompt:    "question",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	defaultAgent, err := agentRepo.GetDefault(ctx)
	require.NoError(t, err)
	execution := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: defaultAgent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "question",
	}
	require.NoError(t, execRepo.Create(ctx, execution))
	require.NoError(t, execRepo.ReplaceReasoningReplay(ctx, execution.ID, "stale thought", nil))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(execRepo, nil)
	_, err = adapter.Call(ctx, llmcontracts.AgentRequest{
		Ctx:       ctx,
		Operation: llmcontracts.OperationDirect,
		ExecID:    execution.ID,
		Message:   "question",
		Agent: models.LLMConfig{
			Name:       "Kimi",
			Provider:   models.ProviderOpenAICompatible,
			AuthMethod: models.AuthMethodAPIKey,
			Model:      "kimi-k3",
			APIKey:     "test-key",
			BaseURL:    srv.URL + "/v1/",
			PresetSlug: "vllm",
			Transport:  "chat_completions",
		},
	}, ".")
	require.NoError(t, err)

	stored, err := execRepo.GetByID(ctx, execution.ID)
	require.NoError(t, err)
	require.Empty(t, stored.ReasoningContent)
	replay, err := execRepo.ReplayMessagesByExecutionIDs(ctx, []string{execution.ID})
	require.NoError(t, err)
	require.Len(t, replay[execution.ID], 1)
}

// A lifecycle hook must receive its own agent prompt (folded into
// ProjectInstructions by the provider wrapper) while skipping the shared
// coding-agent framing. Previously the lifecycle branch sent an empty System.
func TestCallDirectLifecycleHookKeepsAgentPromptDropsCodingFraming(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"{}\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(nil, nil)
	if _, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation:           llmcontracts.OperationDirect,
		Message:             "HOOK PROMPT",
		ProjectInstructions: "SENTINEL_AGENT_PROMPT",
		LifecycleHookCall:   true,
		Agent: models.LLMConfig{
			Name: "Compatible", Provider: models.ProviderOpenAICompatible,
			AuthMethod: models.AuthMethodAPIKey, Model: "provider/model",
			APIKey: "sk-compatible", BaseURL: srv.URL + "/v1/",
			PresetSlug: "vllm", Transport: "chat_completions",
		},
	}, "."); err != nil {
		t.Fatalf("Call: %v", err)
	}

	payload, _ := json.Marshal(gotBody)
	body := string(payload)
	if !strings.Contains(body, "SENTINEL_AGENT_PROMPT") {
		t.Fatalf("lifecycle hook lost its agent prompt: %s", body)
	}
	if strings.Contains(body, "You are OpenVibely, a coding agent.") {
		t.Fatalf("lifecycle hook must not receive the coding-agent system prompt: %s", body)
	}
}

// Ordinary direct calls keep both the agent prompt and the coding framing.
func TestCallDirectNonLifecycleKeepsBothPrompts(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(nil, nil)
	if _, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
		Operation:           llmcontracts.OperationDirect,
		Message:             "DO WORK",
		ProjectInstructions: "SENTINEL_AGENT_PROMPT",
		Agent: models.LLMConfig{
			Name: "Compatible", Provider: models.ProviderOpenAICompatible,
			AuthMethod: models.AuthMethodAPIKey, Model: "provider/model",
			APIKey: "sk-compatible", BaseURL: srv.URL + "/v1/",
			PresetSlug: "vllm", Transport: "chat_completions",
		},
	}, "."); err != nil {
		t.Fatalf("Call: %v", err)
	}

	payload, _ := json.Marshal(gotBody)
	body := string(payload)
	for _, want := range []string{"SENTINEL_AGENT_PROMPT", "You are OpenVibely, a coding agent."} {
		if !strings.Contains(body, want) {
			t.Fatalf("ordinary direct call missing %q: %s", want, body)
		}
	}
}

func TestCompatibleOutputBudgetsSentToServer(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		window, output, reported, want int
	}{
		{"small default", 8192, 0, 0, 2048},
		{"large explicit", 131072, 65536, 65536, 65536},
		{"reported output equals context", 65536, 0, 65536, 16384},
		{"reported output exceeds context", 65536, 0, 131072, 16384},
		{"saved oversized output", 65536, 65536, 65536, 16384},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				sent = int(body["max_tokens"].(float64))
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()
			_, err := New(nil, nil).Call(context.Background(), llmcontracts.AgentRequest{
				Operation: llmcontracts.OperationDirect, Message: "Say hi",
				Agent: models.LLMConfig{Provider: models.ProviderOpenAICompatible, PresetSlug: "vllm", Model: "small-qwen", AuthMethod: models.AuthMethodAPIKey, BaseURL: srv.URL + "/v1/", Transport: "chat_completions", ProviderContextWindow: tc.window, DefaultMaxTokens: tc.output, ProviderMaxOutputTokens: tc.reported},
			}, ".")
			if err != nil {
				t.Fatal(err)
			}
			if sent != tc.want {
				t.Fatalf("sent max_tokens=%d, want %d", sent, tc.want)
			}

		})
	}
}

func TestNonKimiAdapterPersistsReplay(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	storeEnv := teststores.New(t)
	taskRepo := storeEnv.Stores.Tasks
	agentRepo := storeEnv.Stores.LLMConfigs
	execRepo := storeEnv.Stores.Executions

	task := &models.Task{
		ProjectID: "default",
		Title:     "Clear stale reasoning",
		Category:  models.CategoryChat,
		Status:    models.StatusPending,
		Prompt:    "question",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	defaultAgent, err := agentRepo.GetDefault(ctx)
	require.NoError(t, err)
	execution := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: defaultAgent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "question",
	}
	require.NoError(t, execRepo.Create(ctx, execution))
	require.NoError(t, execRepo.ReplaceReasoningReplay(ctx, execution.ID, "stale thought", nil))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	adapter := New(execRepo, nil)
	_, err = adapter.Call(ctx, llmcontracts.AgentRequest{
		Ctx:       ctx,
		Operation: llmcontracts.OperationDirect,
		ExecID:    execution.ID,
		Message:   "question",
		Agent: models.LLMConfig{
			Name:       "Kimi",
			Provider:   models.ProviderOpenAICompatible,
			AuthMethod: models.AuthMethodAPIKey,
			Model:      "generic-model",
			APIKey:     "test-key",
			BaseURL:    srv.URL + "/v1/",
			PresetSlug: "vllm",
			Transport:  "chat_completions",
		},
	}, ".")
	require.NoError(t, err)

	stored, err := execRepo.GetByID(ctx, execution.ID)
	require.NoError(t, err)
	require.Empty(t, stored.ReasoningContent)
	replay, err := execRepo.ReplayMessagesByExecutionIDs(ctx, []string{execution.ID})
	require.NoError(t, err)
	require.Len(t, replay[execution.ID], 1)
}

func TestAdapterPersistsToolsAcrossFollowupsAndCancellation(t *testing.T) {
	for _, operation := range []llmcontracts.Operation{llmcontracts.OperationDirect, llmcontracts.OperationStreaming} {
		for _, model := range []string{"generic-model", "kimi-k3"} {
			for _, cancelTurn := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/cancel=%t", operation, model, cancelTurn), func(t *testing.T) {
					ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
					stores := teststores.New(t).Stores
					task := &models.Task{ProjectID: "default", Title: "Replay", Category: models.CategoryChat, Status: models.StatusPending, Prompt: "load skill"}
					require.NoError(t, stores.Tasks.Create(ctx, task))
					config, err := stores.LLMConfigs.GetDefault(ctx)
					require.NoError(t, err)
					execution := &models.Execution{TaskID: task.ID, AgentConfigID: config.ID, Status: models.ExecRunning, PromptSent: "load skill"}
					require.NoError(t, stores.Executions.Create(ctx, execution))
					calls := 0
					var last map[string]any
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls++
						require.NoError(t, json.NewDecoder(r.Body).Decode(&last))
						w.Header().Set("Content-Type", "text/event-stream")
						if calls == 1 {
							fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"original thinking sentinel\",\"tool_calls\":[{\"index\":0,\"id\":\"skill-call\",\"type\":\"function\",\"function\":{\"name\":\"skill_view\",\"arguments\":\"{}\"}}]}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
							return
						}
						fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					}))
					defer srv.Close()
					turn, cancel := context.WithCancel(ctx)
					defer cancel()
					turn = llmcontracts.WithRuntimeTools(turn, &llmcontracts.RuntimeTools{Definitions: []llmcontracts.RuntimeToolDefinition{{Name: "skill_view", Access: llmcontracts.RuntimeToolAccessRead, Parameters: json.RawMessage(`{"type":"object"}`)}}, Executor: func(context.Context, string, json.RawMessage) (string, bool, bool, error) {
						if cancelTurn {
							cancel()
						}
						return "loaded skill instructions", true, false, nil
					}})
					agent := models.LLMConfig{Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey, Model: model, PresetSlug: "vllm", APIKey: "test", BaseURL: srv.URL + "/v1", Transport: "chat_completions"}
					_, err = New(stores.Executions, nil).Call(turn, llmcontracts.AgentRequest{Ctx: turn, Operation: operation, Followup: true, Message: "load skill", ExecID: execution.ID, Agent: agent}, ".")
					if cancelTurn {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}
					replay, err := stores.Executions.ReplayMessagesByExecutionIDs(ctx, []string{execution.ID})
					require.NoError(t, err)
					require.Len(t, replay[execution.ID], 1)
					require.Contains(t, replay[execution.ID][0].TranscriptJSON, "loaded skill instructions")
					assertEmptyToolMessage(t, replay[execution.ID][0].TranscriptJSON)
					// The service supplies persisted replay before the adapter runs.
					execution.ReplayMessages = replay[execution.ID]
					_, err = New(stores.Executions, nil).Call(ctx, llmcontracts.AgentRequest{Ctx: ctx, Operation: llmcontracts.OperationStreaming, Message: "continue", Followup: true, ChatHistory: []models.Execution{*execution}, Agent: agent}, ".")
					require.NoError(t, err)
					data, err := json.Marshal(last["messages"])
					require.NoError(t, err)
					require.Contains(t, string(data), "loaded skill instructions")
					require.Contains(t, string(data), "skill-call")
					require.Contains(t, string(data), "original thinking sentinel")
					assertEmptyToolMessage(t, string(data))
				})
			}
		}
	}
}

func TestCanonicalResultPreservesEmptyAssistantText(t *testing.T) {
	res, err := canonicalResult("[Using tool: read_file]\n[Tool read_file done]\ncontents\n[/Tool]", "", llmcontracts.Usage{}, nil)
	require.NoError(t, err)
	require.NotEmpty(t, res.Output)
	require.Empty(t, res.TextOnlyOutput, "a tool-only transcript is not assistant text")
}

func assertEmptyToolMessage(t *testing.T, raw string) {
	t.Helper()
	var messages []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &messages))
	found := false
	for _, message := range messages {
		calls, ok := message["tool_calls"].([]any)
		if message["role"] != "assistant" || !ok || len(calls) == 0 {
			continue
		}
		found = true
		require.Contains(t, message, "content")
		require.Equal(t, "", message["content"])
		require.Equal(t, "original thinking sentinel", message["reasoning_content"])
		require.Equal(t, []any{map[string]any{"id": "skill-call", "type": "function", "function": map[string]any{"name": "skill_view", "arguments": "{}"}}}, calls)
	}
	require.True(t, found, "empty assistant tool message must survive persistence and replay")
}

func TestQwen4MaxToolRoundTripAndHistory(t *testing.T) {
	requests := 0
	var secondMessages []any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		_ = json.Unmarshal(body, &reqBody)
		require.Equal(t, "qwen4-max", reqBody["model"])
		require.Equal(t, "high", reqBody["reasoning_effort"])
		require.Equal(t, float64(262144), reqBody["max_completion_tokens"])
		require.NotContains(t, reqBody, "max_tokens")
		require.NotContains(t, reqBody, "thinking_budget")
		if requests == 2 {
			secondMessages, _ = reqBody["messages"].([]any)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			_, _ = w.Write([]byte(
				"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"  Need memory.\\n\\t思考  \",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"memory_view\",\"arguments\":\"{\\\"handle\\\":\"}}]}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"usage.md\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Read it.\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	ctx := llmcontracts.WithRuntimeTools(context.Background(), &llmcontracts.RuntimeTools{
		Definitions: []llmcontracts.RuntimeToolDefinition{{Name: "memory_view", Description: "read memory", Parameters: json.RawMessage(`{"type":"object"}`), Access: llmcontracts.RuntimeToolAccessRead}},
		Executor: func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
			if name != "memory_view" {
				t.Fatalf("unexpected tool name %q", name)
			}
			return "memory contents", true, false, nil
		},
	})

	adapter := New(nil, nil)
	res, err := adapter.Call(ctx, llmcontracts.AgentRequest{
		Ctx:         ctx,
		Operation:   llmcontracts.OperationStreaming,
		Message:     "Use memory",
		Followup:    true,
		ChatHistory: []models.Execution{{Status: models.ExecCompleted, PromptSent: "Earlier", Output: "Answer", ReasoningContent: "  earlier\n\t推理  "}},
		Agent: models.LLMConfig{
			Name:             "Compatible",
			DefaultMaxTokens: 999999,
			ExtraBodyJSON:    `{"thinking_budget":123,"max_tokens":9999999,"max_completion_tokens":9999999}`,
			Provider:         models.ProviderOpenAICompatible,
			AuthMethod:       models.AuthMethodAPIKey,
			Model:            "qwen4-max",
			APIKey:           "sk-compatible",
			BaseURL:          srv.URL + "/v1/",
			PresetSlug:       "vllm",
			Transport:        "chat_completions",
		},
	}, ".")
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if res.TextOnlyOutput != "Read it." {
		t.Fatalf("output = %q", res.Output)
	}
	foundHistory := false
	foundToolMessage := false
	foundReasoningMessage := false
	for _, raw := range secondMessages {
		msg, _ := raw.(map[string]any)
		if msg["reasoning_content"] == "  earlier\n\t推理  " {
			foundHistory = true
		}
		if msg["role"] == "tool" && msg["tool_call_id"] == "call_1" && msg["content"] == "memory contents" {
			foundToolMessage = true
		}
		if msg["role"] == "assistant" && msg["reasoning_content"] == "  Need memory.\n\t思考  " {
			foundReasoningMessage = true
		}
	}
	require.True(t, foundHistory)
	if !foundToolMessage {
		t.Fatalf("tool result message not replayed: %#v", secondMessages)
	}
	if !foundReasoningMessage {
		t.Fatalf("assistant reasoning content not replayed: %#v", secondMessages)
	}
}

func TestQwen4MaxEfforts(t *testing.T) {
	for _, effort := range []string{"", "low", "high", "xhigh", "medium", "max", "none"} {
		t.Run(effort, func(t *testing.T) {
			var payload map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()
			_, err := New(nil, nil).Call(context.Background(), llmcontracts.AgentRequest{
				Operation: llmcontracts.OperationDirect, Message: "hello", DisableTools: true,
				Agent: models.LLMConfig{Provider: models.ProviderOpenAICompatible, Model: "qwen4-max", ReasoningEffort: effort, AuthMethod: models.AuthMethodAPIKey, APIKey: "test", BaseURL: srv.URL, PresetSlug: "vllm", ExtraBodyJSON: `{"thinking_budget":100,"reasoning_effort":"max"}`},
			}, ".")
			require.NoError(t, err)
			want := effort
			if want != "low" && want != "high" && want != "xhigh" {
				want = "high"
			}
			require.Equal(t, want, payload["reasoning_effort"])
			require.Equal(t, "qwen4-max", payload["model"])
			require.Equal(t, float64(16384), payload["max_completion_tokens"])
			require.NotContains(t, payload, "thinking_budget")
			require.NotContains(t, payload, "max_tokens")
		})
	}
}

func TestCompatibleRequestExtrasMistralLarge4Reasoning(t *testing.T) {
	for _, model := range []string{"mistral-large-4", "mistral-large-4-0", "mistral-large-4-preview", "mistral-small-2603"} {
		for _, preset := range []string{"mistral", "custom", "openrouter", ""} {
			for _, effort := range []string{"low", "medium", "high", "", "none", "minimal", "xhigh", "max", "invalid"} {
				t.Run(model+"/"+preset+"/"+effort, func(t *testing.T) {
					_, body, err := compatibleRequestExtras(models.LLMConfig{Model: model, PresetSlug: preset, ReasoningEffort: effort})
					require.NoError(t, err)
					supported := preset == "mistral" && (model == "mistral-large-4" || model == "mistral-large-4-0") && (effort == "low" || effort == "medium" || effort == "high")
					if supported {
						require.Equal(t, effort, body["reasoning_effort"])
					} else {
						require.NotContains(t, body, "reasoning_effort")
					}
				})
			}
		}
	}
}

func TestAdapterMistralLarge4ReasoningRequest(t *testing.T) {
	for _, model := range []string{"mistral-large-4", "mistral-large-4-0"} {
		t.Run(model, func(t *testing.T) {
			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			}))
			defer srv.Close()
			adapter := New(nil, nil)
			_, err := adapter.Call(context.Background(), llmcontracts.AgentRequest{
				Operation: llmcontracts.OperationDirect, Message: "question",
				Agent: models.LLMConfig{Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
					Model: model, APIKey: "test-key", BaseURL: srv.URL + "/v1/", PresetSlug: "mistral", Transport: "chat_completions", ReasoningEffort: "high", CustomAuthConfigJSON: `{"allow_private_endpoints":true}`},
			}, ".")
			require.NoError(t, err)
			require.Equal(t, model, gotBody["model"])
			require.Equal(t, "high", gotBody["reasoning_effort"])
			require.NotContains(t, gotBody, "reasoning")
		})
	}
}

// Contract coverage for the Coding Plan Chat Completions image schema documented at
// https://docs.z.ai/devpack/latest-model and https://docs.z.ai/api-reference/llm/chat-completion.
// This mock exercises our wire format and tool loop, not live provider availability.
func TestZAICodingPlanImageStreamingToolRoundTrip(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/coding/paas/v4/chat/completions" || r.Header.Get("Authorization") != "Bearer coding-plan-test-key" {
			t.Errorf("unexpected endpoint/auth: %s", r.URL.Path)
			http.Error(w, "bad endpoint/auth", http.StatusBadRequest)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "text/event-stream")
		if len(bodies) == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Inspecting image.\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_read\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"file_path\\\":\\\"note.txt\\\"}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Image and note checked.\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	workDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "note.txt"), []byte("coding vision fixture"), 0600))
	// A valid 1x1 PNG, sent through the normal attachment reader.
	const pngBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aX1cAAAAASUVORK5CYII="
	imageBytes, err := base64.StdEncoding.DecodeString(pngBase64)
	require.NoError(t, err)
	imagePath := filepath.Join(workDir, "pixel.png")
	require.NoError(t, os.WriteFile(imagePath, imageBytes, 0600))
	res, err := New(nil, nil).Call(context.Background(), llmcontracts.AgentRequest{
		Operation: llmcontracts.OperationStreaming, Message: "Inspect the image and read note.txt",
		Attachments: []models.Attachment{{FileName: "pixel.png", FilePath: imagePath, MediaType: "image/png"}},
		Agent: models.LLMConfig{Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
			Model: "glm-5.4", APIKey: "coding-plan-test-key", BaseURL: srv.URL + "/api/coding/paas/v4", PresetSlug: "zai_coding_plan", Transport: "chat_completions",
			CustomAuthConfigJSON: `{"allow_private_endpoints":true}`}, // Allow only the local mock in this test.
	}, workDir)
	require.NoError(t, err)
	require.Contains(t, res.Output, "Image and note checked.")
	require.Len(t, bodies, 2)
	for _, body := range bodies {
		require.Equal(t, "glm-5.4", body["model"])
		require.Equal(t, true, body["stream"])
		require.NotContains(t, body, "reasoning_effort")
		foundImage, foundTool := false, false
		for _, raw := range body["messages"].([]any) {
			msg := raw.(map[string]any)
			if parts, ok := msg["content"].([]any); ok {
				for _, part := range parts {
					p := part.(map[string]any)
					if p["type"] == "image_url" {
						require.Equal(t, "data:image/png;base64,"+pngBase64, p["image_url"].(map[string]any)["url"])
						foundImage = true
					}
				}
			}
		}
		for _, raw := range body["tools"].([]any) {
			tool := raw.(map[string]any)
			if tool["function"].(map[string]any)["name"] == "read_file" {
				require.Equal(t, "function", tool["type"])
				foundTool = true
			}
		}
		require.True(t, foundImage, "image missing from request")
		require.True(t, foundTool, "read_file missing from tools")
	}
	messages := bodies[1]["messages"].([]any)
	result := messages[len(messages)-1].(map[string]any)
	require.Equal(t, "tool", result["role"])
	require.Equal(t, "call_read", result["tool_call_id"])
	require.Contains(t, result["content"], "coding vision fixture")
	assistant := messages[len(messages)-2].(map[string]any)
	require.Equal(t, "assistant", assistant["role"])
	require.Equal(t, "call_read", assistant["tool_calls"].([]any)[0].(map[string]any)["id"])
}

func TestGigaChat4ExtrasScopeAndDefaults(t *testing.T) {
	for _, model := range []string{"ai-sage/GigaChat4-37B-A4B", "ai-sage/GigaChat4-708B-A41B", "custom-gigachat", "ai-sage/GigaChat4-other", "unrelated"} {
		for _, mode := range []string{"", "instant", "reasoning"} {
			_, body, err := compatibleRequestExtras(models.LLMConfig{Model: model, ReasoningEffort: mode, ExtraBodyJSON: `{"reasoning_effort":"high","chat_template_kwargs":{"reasoning":false,"other":42},"top_p":0.9}`})
			require.NoError(t, err)
			kwargs := body["chat_template_kwargs"].(map[string]interface{})
			require.Equal(t, float64(42), kwargs["other"])
			require.Equal(t, 0.9, body["top_p"])
			if models.IsGigaChat4(model) {
				require.NotContains(t, body, "reasoning_effort")
				require.Equal(t, mode == "reasoning", kwargs["reasoning"])
			} else {
				require.Equal(t, "high", body["reasoning_effort"])
				require.Equal(t, false, kwargs["reasoning"])
			}
		}
	}
	_, body, err := compatibleRequestExtras(models.LLMConfig{Model: "ai-sage/GigaChat4-37B-A4B"})
	require.NoError(t, err)
	require.NotContains(t, body, "chat_template_kwargs") // Unset mode preserves the server default.
}

func TestAdapterStep5ReasoningRequest(t *testing.T) {
	for _, tc := range []struct{ preset, model, effort, want string }{
		{"stepfun", "step-5", "low", "low"},
		{"stepfun", "step-5", "medium", "medium"},
		{"stepfun", "step-5", "high", "high"},
		{"stepfun", "step-5", "xhigh", "xhigh"},
		{"stepfun", "step-5", "max", "max"},
		{"stepfun", "step-5", "", ""},
		{"stepfun", "step-5", "unsupported", ""},
		{"stepfun", "step-5-preview", "max", ""},
		{"stepfun", "step-3.7-flash", "high", ""},
		{"stepfun", "STEP-5", "max", ""},
		{"stepfun_step_plan", "step-5", "max", ""},
		{"custom", "step-5", "max", ""},
		{"openrouter", "step-5", "max", ""},
	} {
		t.Run(tc.preset+"/"+tc.model+"/"+tc.effort, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			}))
			defer srv.Close()
			_, err := New(nil, nil).Call(context.Background(), llmcontracts.AgentRequest{
				Operation: llmcontracts.OperationDirect, Message: "question",
				Agent: models.LLMConfig{Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey, Model: tc.model, PresetSlug: tc.preset, ReasoningEffort: tc.effort, APIKey: "test", BaseURL: srv.URL + "/v1/", Transport: "chat_completions", ExtraBodyJSON: `{"custom_field":{"enabled":true}}`, CustomAuthConfigJSON: `{"allow_private_endpoints":true}`},
			}, ".")
			require.NoError(t, err)
			require.Equal(t, tc.model, body["model"])
			require.Equal(t, map[string]any{"enabled": true}, body["custom_field"])
			if tc.want == "" {
				require.NotContains(t, body, "reasoning_effort")
			} else {
				require.Equal(t, tc.want, body["reasoning_effort"])
			}
		})
	}
	// Explicit extra-body overrides remain available for unsupported IDs/presets.
	_, body, err := compatibleRequestExtras(models.LLMConfig{Model: "step-5-preview", PresetSlug: "stepfun", ReasoningEffort: "max", ExtraBodyJSON: `{"reasoning_effort":"low"}`})
	require.NoError(t, err)
	require.Equal(t, "low", body["reasoning_effort"])
}

func TestOAuthRefreshRejectsAccountChange(t *testing.T) {
	for _, change := range []string{"move", "reconnect"} {
		t.Run(change, func(t *testing.T) {
			env := teststores.New(t)
			repo := env.Stores.LLMConfigs
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			cfg := models.LLMConfig{Name: "Managed", Model: "test", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", BaseURL: "https://openvibely.ai/inference/v1", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "original"}
			require.NoError(t, repo.Create(ctx, &cfg))
			original := cfg
			if change == "move" {
				other := cfg
				other.ID = ""
				other.Name = "Other account"
				other.OAuthConnectionID = ""
				other.OAuthAccessToken = "replacement"
				require.NoError(t, repo.Create(ctx, &other))
				require.NoError(t, repo.MoveModelsToOAuthConnection(ctx, []string{cfg.ID}, other.OAuthConnectionID))
			} else {
				updated, err := repo.ReplaceLinkedOAuthConnectionWithProfileIfRevision(ctx, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider, "replacement", "", 0, "different-account", "", "")
				require.NoError(t, err)
				require.True(t, updated)
			}
			adapter := NewWithConfigRepo(repo, nil, nil)
			result, err := adapter.ensureFreshOAuth(ctx, original, true, "original")
			require.ErrorContains(t, err, "configuration changed")
			require.Equal(t, "original", result.OAuthAccessToken, "old request must not adopt a replacement account")
			current, err := repo.GetByID(ctx, cfg.ID)
			require.NoError(t, err)
			require.Equal(t, "replacement", current.OAuthAccessToken)
			// Ordinary token rotation within the same connection generation is reusable.
			snapshot := *current
			updated, err := repo.UpdateLinkedOAuthConnectionTokensIfRevision(ctx, cfg.ID, current.OAuthConnectionID, current.OAuthConfigRevision, current.Provider, "rotated", "", 0)
			require.NoError(t, err)
			require.True(t, updated)
			result, err = adapter.ensureFreshOAuth(ctx, snapshot, true, "replacement")
			require.NoError(t, err)
			require.Equal(t, "rotated", result.OAuthAccessToken)
		})
	}
}

func TestInferenceRefreshPersistsReconnectState(t *testing.T) {
	for _, permanent := range []bool{false, true} {
		t.Run(fmt.Sprint(permanent), func(t *testing.T) {
			env := teststores.New(t)
			repo := env.Stores.LLMConfigs
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.WriteHeader(400)
				if permanent {
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				} else {
					_, _ = w.Write([]byte(`{"error":"invalid_request"}`))
				}
			}))
			defer srv.Close()
			cfg := models.LLMConfig{Name: "Custom OAuth", Model: "test", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodOAuth, BaseURL: "https://example.com/v1", OAuthAccessToken: "old", OAuthRefreshToken: "refresh", CustomAuthConfigJSON: llmcustomauth.MarshalConfig(llmcustomauth.Config{RefreshURL: srv.URL, AllowPrivateEndpoints: true})}
			require.NoError(t, repo.Create(ctx, &cfg))
			adapter := NewWithConfigRepo(repo, nil, nil)
			for i := 0; i < 2; i++ {
				_, err := adapter.ensureFreshOAuth(ctx, cfg, true, "old")
				require.Error(t, err)
				if permanent {
					require.ErrorIs(t, err, llmcustomauth.ErrReauthenticationRequired)
				}
			}
			saved, err := repo.GetByID(ctx, cfg.ID)
			require.NoError(t, err)
			require.Equal(t, permanent, saved.OAuthNeedsReauth)
			if permanent {
				require.Equal(t, 1, calls)
				_, err = adapter.currentOAuthAgent(ctx, cfg)
				require.ErrorIs(t, err, llmcustomauth.ErrReauthenticationRequired)
			} else {
				require.Equal(t, 2, calls)
			}
		})
	}
}
