package openaiclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/llm/tokenestimate"
	"github.com/openvibely/openvibely/internal/testutil/retrytest"
)

func TestCompletionsContinuationPreflightUsesByteEstimate(t *testing.T) {
	messages := []completionsMessage{{Role: "assistant", Content: strings.Repeat("{}", 4000)}}
	opts := &CompletionsOptions{ContextWindow: 6000, MaxOutputTokens: 1000}
	if err := ensureCompletionsRequestFits(messages, nil, opts); err != nil {
		t.Fatalf("moderate ASCII payload should fit: %v", err)
	}
	messages[0].Content = strings.Repeat("{}", 10000)
	if err := ensureCompletionsRequestFits(messages, nil, opts); err == nil || !llmcontracts.ErrorIs(err, llmcontracts.ErrorContextWindowExceeded) {
		t.Fatalf("err=%v, want typed rejection for oversized payload", err)
	}
}

type completionsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f completionsRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type failingCompletionsBody struct{}

func TestExclusiveCompletionsRequestUserInput(t *testing.T) {
	calls := make([]CompletionsToolCall, 2)
	calls[0].Function.Name = "create_task"
	calls[1].Function.Name = "request_user_input"
	if got := exclusiveCompletionsRequestUserInput(calls); got != 1 {
		t.Fatalf("exclusive request index = %d, want 1", got)
	}
	if got := exclusiveCompletionsRequestUserInput(calls[:1]); got != -1 {
		t.Fatalf("single tool request index = %d, want -1", got)
	}
}

func (failingCompletionsBody) Read([]byte) (int, error) {
	return 0, errors.New("read: operation timed out")
}
func (failingCompletionsBody) Close() error { return nil }

func TestSendCompletionsRetriesStreamTimeoutBeforeOutput(t *testing.T) {
	attempts := 0
	client := NewWithCompatibleAPIKey("test-key", "https://compatible.test/v1", "", "")
	client.httpClient = &http.Client{Transport: completionsRoundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		body := io.ReadCloser(failingCompletionsBody{})
		if attempts == 2 {
			body = io.NopCloser(strings.NewReader(
				"data: {\"choices\":[{\"delta\":{\"content\":\"retry succeeded\"}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
	})}

	var streamed strings.Builder
	resp, err := client.SendCompletions(retrytest.Context(), "test", &CompletionsOptions{
		DisableTools: true,
		OnText: func(text string) {
			streamed.WriteString(text)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || resp.Text != "retry succeeded" {
		t.Fatalf("attempts/text = %d/%q, want 2/retry succeeded", attempts, resp.Text)
	}
	if streamed.String() != "retry succeeded" {
		t.Fatalf("streamed text = %q, want retry succeeded", streamed.String())
	}
}

func TestSendCompletionsRetriesStreamAfterOutputFromTurnState(t *testing.T) {
	attempts := 0
	client := NewWithCompatibleAPIKey("test-key", "https://compatible.test/v1", "", "")
	client.httpClient = &http.Client{Transport: completionsRoundTripFunc(func(*http.Request) (*http.Response, error) {
		attempts++
		if attempts == 2 {
			body := io.NopCloser(strings.NewReader(
				"data: {\"choices\":[{\"delta\":{\"content\":\"retry succeeded\"}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
		}
		body := io.NopCloser(io.MultiReader(
			strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"),
			failingCompletionsBody{},
		))
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
	})}

	var streamed strings.Builder
	resp, err := client.SendCompletions(retrytest.Context(), "test", &CompletionsOptions{
		DisableTools: true,
		OnText: func(text string) {
			streamed.WriteString(text)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || resp.Text != "retry succeeded" {
		t.Fatalf("attempts/text = %d/%q, want 2/retry succeeded", attempts, resp.Text)
	}
	// The provider response is rebuilt from retry state, while the live stream
	// intentionally preserves text already emitted by the failed attempt.
	if streamed.String() != "partialretry succeeded" {
		t.Fatalf("streamed text = %q, want partialretry succeeded", streamed.String())
	}
}

func TestParseCompletionsStreamRejectsMissingTerminalEvent(t *testing.T) {
	client := NewWithAPIKey("test-key")
	_, err := client.parseCompletionsStream(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"), nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want unexpected EOF", err)
	}
}

func TestCompletionsOptions_DefaultMaxTurnsNoLimit(t *testing.T) {
	client := NewWithAPIKey("test-key")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	opts := &CompletionsOptions{}
	_, err := client.SendCompletions(ctx, "test", opts)
	if err == nil {
		t.Fatal("expected error from canceled context, got nil")
	}

	if opts.MaxTurns != math.MaxInt32 {
		t.Fatalf("expected MaxTurns default to no limit (%d), got %d", math.MaxInt32, opts.MaxTurns)
	}
}

func TestSendCompletionsDistinguishesZeroFromOmittedTemperature(t *testing.T) {
	tests := []struct {
		name        string
		temperature float64
		wantPresent bool
	}{
		{name: "omitted", temperature: OmittedTemperature()},
		{name: "explicit zero", wantPresent: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotBody map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Fatalf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			}))
			defer srv.Close()

			client := NewWithCompatibleAPIKey("test-key", srv.URL+"/v1", "", "")
			_, err := client.SendCompletions(context.Background(), "test", &CompletionsOptions{
				DisableTools: true,
				Temperature:  tt.temperature,
			})
			if err != nil {
				t.Fatalf("SendCompletions: %v", err)
			}
			gotTemperature, present := gotBody["temperature"]
			if present != tt.wantPresent {
				t.Fatalf("temperature present = %v, want %v; body=%#v", present, tt.wantPresent, gotBody)
			}
			if present && gotTemperature != float64(0) {
				t.Fatalf("temperature = %#v, want 0", gotTemperature)
			}
		})
	}
}

func TestSendCompletionsGPT6SolLunaReasoningCompatibility(t *testing.T) {
	tests := []struct {
		name            string
		model           string
		effort          string
		disableTools    bool
		wantEffort      string
		wantTemperature bool
	}{
		{name: "sol reasoning omits sampling", model: "gpt-6-sol", effort: "high", disableTools: true, wantEffort: "high"},
		{name: "6.1 sol reasoning omits sampling", model: "gpt-6.1-sol", effort: "high", disableTools: true, wantEffort: "high"},
		{name: "6.1 sol rejects none", model: "gpt-6.1-sol", effort: "none", disableTools: true, wantEffort: "medium"},
		{name: "luna none permits sampling", model: "gpt-6-luna", effort: "none", disableTools: true, wantEffort: "none", wantTemperature: true},
		{name: "sol tools constrain chat completions", model: "gpt-6-sol", effort: "max", wantEffort: "none", wantTemperature: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer r.Body.Close()
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatalf("decode request: %v", err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"finish_reason\":\"stop\",\"delta\":{}}]}\n\ndata: [DONE]\n\n"))
			}))
			defer srv.Close()

			client := NewWithCompatibleAPIKey("sk-test", srv.URL+"/", "", "")
			_, err := client.SendCompletions(context.Background(), "test", &CompletionsOptions{
				Model:            tt.model,
				ReasoningEffort:  tt.effort,
				FirstPartyOpenAI: true,
				Temperature:      0.7,
				DisableTools:     tt.disableTools,
			})
			if err != nil {
				t.Fatalf("SendCompletions: %v", err)
			}
			if got := body["reasoning_effort"]; got != tt.wantEffort {
				t.Fatalf("reasoning_effort = %#v, want %q", got, tt.wantEffort)
			}
			_, hasTemperature := body["temperature"]
			if hasTemperature != tt.wantTemperature {
				t.Fatalf("temperature present = %v, want %v; body=%#v", hasTemperature, tt.wantTemperature, body)
			}
		})
	}
}

func TestSendCompletionsGPT6CompatibilityDoesNotAffectCustomProviders(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"finish_reason\":\"stop\",\"delta\":{}}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewWithCompatibleAPIKey("sk-test", srv.URL+"/", "", "")
	_, err := client.SendCompletions(context.Background(), "test", &CompletionsOptions{
		Model:           "gpt-6-sol",
		ReasoningEffort: "high",
		Temperature:     0.7,
		DisableTools:    true,
	})
	if err != nil {
		t.Fatalf("SendCompletions: %v", err)
	}
	if _, ok := body["reasoning_effort"]; ok {
		t.Fatalf("custom provider unexpectedly received first-party reasoning behavior: %#v", body)
	}
	if _, ok := body["temperature"]; !ok {
		t.Fatalf("custom provider temperature was unexpectedly removed: %#v", body)
	}
}

func TestSendCompletions_CompatibleBaseURLAuthAndUsage(t *testing.T) {
	var gotPath string
	var gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"model\":\"provider/model\",\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"total_tokens\":15,\"prompt_tokens_details\":{\"cached_tokens\":4},\"completion_tokens_details\":{\"reasoning_tokens\":2}}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = "https://api.openai.example/v1/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := NewWithCompatibleAPIKey("sk-compatible", srv.URL+"/v1/", "", "")
	resp, err := client.SendCompletions(context.Background(), "test", &CompletionsOptions{
		Model:           "provider/model",
		MaxOutputTokens: 99,
		DisableTools:    true,
	})
	if err != nil {
		t.Fatalf("SendCompletions: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer sk-compatible" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotBody["max_tokens"] != float64(99) {
		t.Fatalf("max_tokens = %#v, want 99", gotBody["max_tokens"])
	}
	if _, ok := gotBody["input"]; ok {
		t.Fatalf("chat completions request must not include Responses input field: %#v", gotBody)
	}
	if _, ok := gotBody["max_output_tokens"]; ok {
		t.Fatalf("chat completions request must not include Responses max_output_tokens field: %#v", gotBody)
	}
	if resp.Text != "Hello" || resp.InputTokens != 12 || resp.OutputTokens != 3 || resp.TotalTokens != 15 || resp.CachedInputTokens != 4 || resp.ReasoningTokens != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.LastContextTokens != 15 {
		t.Fatalf("latest context=%d; cached/reasoning tokens must not be counted twice", resp.LastContextTokens)
	}
}

func TestSendCompletionsPreservesReasoningAcrossRequests(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"current thought\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	client := NewWithCompatibleAPIKey("test-key", srv.URL+"/v1", "", "")
	client.SetCompletionsHistory([]CompletionsHistoryMessage{
		{Role: "user", Content: "prior question"},
		{Role: "assistant", Content: "prior answer", ReasoningContent: "prior thought"},
	})
	_, err := client.SendCompletions(context.Background(), "next question", &CompletionsOptions{DisableTools: true})
	if err != nil {
		t.Fatalf("SendCompletions: %v", err)
	}

	messages, _ := gotBody["messages"].([]any)
	if len(messages) < 3 {
		t.Fatalf("messages = %#v", messages)
	}
	assistant, _ := messages[2].(map[string]any)
	if assistant["reasoning_content"] != "prior thought" {
		t.Fatalf("reasoning_content = %#v, want prior thought", assistant["reasoning_content"])
	}
	if got := client.LastCompletionsReasoningContent(); got != "current thought" {
		t.Fatalf("LastCompletionsReasoningContent() = %q", got)
	}
}

func TestSendCompletionsBoundsDurableToolOutputWhenReplayingLaterTurn(t *testing.T) {
	full := strings.Repeat("!", 5000)
	var replayed string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		for _, raw := range body["messages"].([]any) {
			message := raw.(map[string]any)
			if message["role"] == "tool" && message["tool_call_id"] == "call_old" {
				replayed, _ = message["content"].(string)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	client := NewWithCompatibleAPIKey("test-key", srv.URL+"/v1", "", "")
	call := CompletionsToolCall{ID: "call_old", Type: "function"}
	call.Function.Name = "lookup"
	call.Function.Arguments = "{}"
	client.SetCompletionsHistory([]CompletionsHistoryMessage{
		{Role: "assistant", ToolCalls: []CompletionsToolCall{call}},
		{Role: "tool", Content: full, ToolCallID: "call_old"},
	})
	_, err := client.SendCompletions(context.Background(), "next", &CompletionsOptions{DisableTools: true, ToolOutputTokenLimit: 512})
	if err != nil {
		t.Fatal(err)
	}
	if replayed != tokenestimate.ToolOutputForModelInput(full, 512) {
		t.Fatalf("durable replay was not bounded for model input: bytes=%d", len(replayed))
	}
}

func TestSendCompletionsBoundsDenseToolOutputForModelButPreservesTranscript(t *testing.T) {
	requests := 0
	var modelToolResult string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if requests == 2 {
			messages, _ := body["messages"].([]any)
			for _, raw := range messages {
				message, _ := raw.(map[string]any)
				if message["role"] == "tool" && message["tool_call_id"] == "call_dense" {
					modelToolResult, _ = message["content"].(string)
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_dense\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()

	full := strings.Repeat("!", 5000)
	client := NewWithCompatibleAPIKey("test-key", srv.URL+"/v1", "", "")
	_, err := client.SendCompletions(context.Background(), "question", &CompletionsOptions{
		ToolOutputTokenLimit: 512,
		ExtraTools:           []ToolDefinition{{Type: "function", Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolExecutor:         func(context.Context, string, json.RawMessage) (string, bool, error) { return full, false, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if modelToolResult != tokenestimate.ToolOutputForModelInput(full, 512) {
		t.Fatalf("model tool result was not bounded: bytes=%d", len(modelToolResult))
	}
	transcript := client.LastCompletionsTranscript()
	if len(transcript) < 4 || transcript[3].ToolCallID != "call_dense" || transcript[3].Content != full {
		t.Fatal("durable transcript did not preserve complete paired tool output")
	}
}

func TestSendCompletionsCapturesCompleteToolTranscript(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "text/event-stream")
		if requests == 1 {
			_, _ = w.Write([]byte(
				"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"tool thought\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]}}]}\n\n" +
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
			return
		}
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"final thought\",\"content\":\"answer\"}}]}\n\n" +
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	client := NewWithCompatibleAPIKey("test-key", srv.URL+"/v1", "", "")
	_, err := client.SendCompletions(context.Background(), "question", &CompletionsOptions{
		ExtraTools: []ToolDefinition{{
			Type:       "function",
			Name:       "lookup",
			Parameters: json.RawMessage(`{"type":"object"}`),
		}},
		ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
			return "tool result", false, nil
		},
	})
	if err != nil {
		t.Fatalf("SendCompletions: %v", err)
	}

	transcript := client.LastCompletionsTranscript()
	if len(transcript) != 5 {
		t.Fatalf("transcript = %#v, want five messages", transcript)
	}
	if !strings.HasPrefix(transcript[0].Content, "<openvibely_execution_environment>") {
		t.Fatal("missing persisted environment")
	}
	transcript = transcript[1:]
	if transcript[0].Role != "user" || transcript[0].Content != "question" {
		t.Fatalf("user transcript = %#v", transcript[0])
	}
	if transcript[1].Role != "assistant" || transcript[1].ReasoningContent != "tool thought" ||
		len(transcript[1].ToolCalls) != 1 || transcript[1].ToolCalls[0].ID != "call_1" {
		t.Fatalf("tool-call transcript = %#v", transcript[1])
	}
	if transcript[2].Role != "tool" || transcript[2].ToolCallID != "call_1" || transcript[2].Content != "tool result" {
		t.Fatalf("tool-result transcript = %#v", transcript[2])
	}
	if transcript[3].Role != "assistant" || transcript[3].ReasoningContent != "final thought" || transcript[3].Content != "answer" {
		t.Fatalf("final transcript = %#v", transcript[3])
	}
}

func TestSendCompletions_CompatibleBaseURLAllowsMissingAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Fatalf("Authorization = %q, want empty", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Local\"}}]}\n\n" +
				"data: {\"choices\":[{\"finish_reason\":\"stop\",\"delta\":{}}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	client := NewWithCompatibleAPIKey("", srv.URL+"/v1/", "", "")
	resp, err := client.SendCompletions(context.Background(), "test", &CompletionsOptions{DisableTools: true})
	if err != nil {
		t.Fatalf("SendCompletions: %v", err)
	}
	if resp.Text != "Local" {
		t.Fatalf("Text = %q", resp.Text)
	}
}

func TestSendCompletions_ExtraHeadersAndBodyProtectOwnedFields(t *testing.T) {
	var gotBody map[string]any
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Provider-Route")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Done\"}}]}\n\n" +
				"data: {\"choices\":[{\"finish_reason\":\"stop\",\"delta\":{}}]}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	client := NewWithCompatibleAPIKey("sk-compatible", srv.URL+"/v1/", "", "")
	_, err := client.SendCompletions(context.Background(), "test", &CompletionsOptions{
		Model:        "real-model",
		DisableTools: true,
		ExtraHeaders: map[string]string{"X-Provider-Route": "openrouter"},
		ExtraBody: map[string]any{
			"model":            "evil-model",
			"stream":           false,
			"reasoning_effort": "high",
		},
	})
	if err != nil {
		t.Fatalf("SendCompletions: %v", err)
	}
	if gotHeader != "openrouter" {
		t.Fatalf("X-Provider-Route = %q", gotHeader)
	}
	if gotBody["model"] != "real-model" || gotBody["stream"] != true {
		t.Fatalf("protected fields were overridden: %#v", gotBody)
	}
	if gotBody["reasoning_effort"] != "high" {
		t.Fatalf("allowed extra body missing: %#v", gotBody)
	}
}

func TestSendCompletions_DisableToolsSuppressesExtraTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		_ = json.Unmarshal(body, &reqBody)
		if _, ok := reqBody["tools"]; ok {
			t.Fatalf("expected no tools when DisableTools=true, got %#v", reqBody["tools"])
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Done.\"}}]}\n\n" +
				"data: {\"choices\":[{\"finish_reason\":\"stop\",\"delta\":{}}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := NewWithAPIKey("sk-test")
	_, err := client.SendCompletions(context.Background(), "test", &CompletionsOptions{
		Model:        "gpt-5.3-codex",
		DisableTools: true,
		ExtraTools: []ToolDefinition{
			{Name: "memory_view", Description: "Load an authorized selected memory"},
		},
	})
	if err != nil {
		t.Fatalf("SendCompletions: %v", err)
	}
}

func TestSendCompletions_ToolFilterRemovesDeniedToolsFromRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		_ = json.Unmarshal(body, &reqBody)

		tools, ok := reqBody["tools"].([]any)
		if !ok || len(tools) != 1 {
			t.Fatalf("expected memory_view runtime tool only, got %#v", reqBody["tools"])
		}
		seen := map[string]bool{}
		for _, rawTool := range tools {
			tool, _ := rawTool.(map[string]any)
			function, _ := tool["function"].(map[string]any)
			name, _ := function["name"].(string)
			seen[name] = true
		}
		if !seen["memory_view"] {
			t.Fatalf("expected memory_view only, got %#v", seen)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"choices\":[{\"delta\":{\"content\":\"Done.\"}}]}\n\n" +
				"data: {\"choices\":[{\"finish_reason\":\"stop\",\"delta\":{}}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\n" +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := NewWithAPIKey("sk-test")
	resp, err := client.SendCompletions(context.Background(), "test", &CompletionsOptions{
		Model: "gpt-5.3-codex",
		ExtraTools: []ToolDefinition{
			{
				Type:        "function",
				Name:        "memory_view",
				Description: "Load an authorized selected memory",
			},
		},
		ToolFilter: func(name string) bool { return name == "memory_view" },
	})
	if err != nil {
		t.Fatalf("SendCompletions: %v", err)
	}
	if resp.Text != "Done." {
		t.Errorf("Text = %q", resp.Text)
	}
}

func TestSendCompletions_ImageAttachment(t *testing.T) {
	for _, fromFile := range []bool{false, true} {
		name := "bytes"
		if fromFile {
			name = "file"
		}
		t.Run(name, func(t *testing.T) {
			att := &FileAttachment{FileName: "test.png", MediaType: "image/png", Data: []byte("fake-png-data")}
			if fromFile {
				att.FilePath = filepath.Join(t.TempDir(), att.FileName)
				if err := os.WriteFile(att.FilePath, att.Data, 0600); err != nil {
					t.Fatal(err)
				}
				att.Data = nil
			}
			client := NewWithCompatibleAPIKey("test-key", "https://compatible.test/v1", "", "")
			calls := 0
			client.httpClient = &http.Client{Transport: completionsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				var body struct {
					Messages []struct {
						Role    string
						Content json.RawMessage
					}
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				want := []map[string]any{
					{"type": "text", "text": "describe screenshot"},
					{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,ZmFrZS1wbmctZGF0YQ=="}},
				}
				var content []map[string]any
				if len(body.Messages) != 2 {
					t.Fatalf("unexpected messages: %#v", body.Messages)
				}
				if err := json.Unmarshal(body.Messages[1].Content, &content); err != nil {
					t.Fatal(err)
				}
				if body.Messages[1].Role != "user" || !reflect.DeepEqual(content, want) {
					t.Fatalf("unexpected messages: %#v", body.Messages)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n"))}, nil
			})}
			_, err := client.SendCompletions(context.Background(), "describe screenshot", &CompletionsOptions{DisableTools: true, Attachments: []*FileAttachment{att}})
			if err != nil || calls != 1 {
				t.Fatalf("SendCompletions error = %v, requests = %d; want nil, 1", err, calls)
			}
		})
	}
}

func TestSendCompletions_ImageLoadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.png")
	client := NewWithCompatibleAPIKey("test-key", "https://compatible.test/v1", "", "")
	client.httpClient = &http.Client{Transport: completionsRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("must not send a request after attachment loading fails")
		return nil, nil
	})}
	resp, err := client.SendCompletions(context.Background(), "describe screenshot", &CompletionsOptions{
		DisableTools: true,
		Attachments:  []*FileAttachment{{FileName: "missing.png", MediaType: "image/png", FilePath: path}},
	})
	if resp != nil || !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "load attachment missing.png: read attachment "+path+":") {
		t.Fatalf("SendCompletions = %v, %v; want nil response and wrapped read error", resp, err)
	}
}

func TestCompletionsCancellationRetainsCompletedTools(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"skill-call\",\"type\":\"function\",\"function\":{\"name\":\"skill_view\",\"arguments\":\"{}\"}}]}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()
	client := NewWithCompatibleAPIKey("test", srv.URL+"/v1", "", "")
	_, err := client.SendCompletions(ctx, "load skill", &CompletionsOptions{ExtraTools: []ToolDefinition{{Name: "skill_view", Type: "function", Parameters: json.RawMessage(`{"type":"object"}`)}}, ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
		cancel()
		return "loaded instructions", false, nil
	}})
	if err == nil {
		t.Fatal("expected cancellation")
	}
	found := false
	for _, m := range client.LastCompletionsTranscript() {
		if m.Role == "tool" && m.ToolCallID == "skill-call" && m.Content == "loaded instructions" {
			found = true
		}
	}
	if !found {
		t.Fatal("lost completed skill result on cancellation")
	}
}

func TestCompletionsToolBoundarySteering(t *testing.T) {
	for _, mode := range []string{"text", "empty", "error"} {
		t.Run(mode, func(t *testing.T) {
			requests, executed, callbacks := 0, 0, 0
			callbackErr := errors.New("steering unavailable")
			client := NewWithCompatibleAPIKey("test-key", "https://compatible.test/v1", "", "")
			client.httpClient = &http.Client{Transport: completionsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				var body struct {
					Messages []completionsMessage `json:"messages"`
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				delta := map[string]any{"content": "finished"}
				stop := "stop"
				if requests == 1 {
					delta = map[string]any{"tool_calls": []any{
						map[string]any{"index": 0, "id": "a", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"file_path":"fixture.txt"}`}},
						map[string]any{"index": 1, "id": "b", "type": "function", "function": map[string]any{"name": "read_file", "arguments": `{"file_path":"fixture.txt"}`}},
					}}
					stop = "tool_calls"
				} else {
					if requests != 2 {
						t.Fatalf("unexpected request %d", requests)
					}
					if body.Messages[len(body.Messages)-1].Content != "worker mail" {
						t.Fatal("missing separate mailbox entry")
					}
					body.Messages = body.Messages[:len(body.Messages)-1]
					tail := body.Messages[len(body.Messages)-3:]
					if mode == "text" {
						if tail[0].Role != "tool" || tail[0].ToolCallID != "a" || tail[1].Role != "tool" || tail[1].ToolCallID != "b" || tail[2].Role != "user" || tail[2].Content != "Change direction" {
							t.Fatalf("steering must follow both tool results: %+v", tail)
						}
					} else if tail[2].Role != "tool" {
						t.Fatalf("empty steering added a message: %+v", tail)
					}
				}
				raw, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": stop}}})
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + string(raw) + "\n\ndata: [DONE]\n\n"))}, nil
			})}
			var deliveredMail bool
			_, err := client.SendCompletions(context.Background(), "Inspect", &CompletionsOptions{
				Model: "fixture", WorkDir: t.TempDir(), MaxTurns: 4,
				ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
					executed++
					return "result", false, nil
				},
				Mailbox: llmcontracts.MailboxInput{AfterResponse: func(context.Context) ([]llmcontracts.AgentMessage, error) {
					if deliveredMail {
						return nil, nil
					}
					deliveredMail = true
					return []llmcontracts.AgentMessage{{Text: "worker mail"}}, nil
				}},
				OnToolBoundarySteering: func(context.Context) (string, error) {
					callbacks++
					if executed != 2 {
						t.Fatalf("steering ran before tools finished: %d", executed)
					}
					switch mode {
					case "error":
						return "", callbackErr
					case "empty":
						return "  ", nil
					default:
						return "Change direction", nil
					}
				},
			})
			if mode == "error" {
				if !errors.Is(err, callbackErr) || requests != 1 {
					t.Fatalf("err=%v requests=%d", err, requests)
				}
			} else if err != nil || requests != 2 {
				t.Fatalf("err=%v requests=%d", err, requests)
			}
			if callbacks != 1 {
				t.Fatalf("callbacks=%d", callbacks)
			}
			found := false
			for _, message := range client.lastCompletionsTranscript {
				if message.Role == "user" && message.Content == "Change direction" {
					found = true
				}
			}
			if found != (mode == "text") {
				t.Fatalf("saved steering=%v mode=%s", found, mode)
			}
		})
	}
}

func TestSendCompletions_InlineTextMedia(t *testing.T) {
	for _, mediaType := range []string{"text/plain", "text/markdown", "application/json", "application/x-ndjson", "application/octet-stream"} {
		t.Run(mediaType, func(t *testing.T) {
			att := &FileAttachment{FileName: "sample", MediaType: mediaType, Data: []byte("{\"value\": \"hello\"}\n")}
			client := NewWithCompatibleAPIKey("test-key", "https://compatible.test/v1", "", "")
			calls := 0
			client.httpClient = &http.Client{Transport: completionsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				var body struct {
					Messages []struct {
						Role    string
						Content json.RawMessage
					}
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				want := []map[string]any{
					{"type": "text", "text": "read attachment"},
				}
				if mediaType != "application/x-ndjson" && mediaType != "application/octet-stream" {
					want = append(want, map[string]any{"type": "text", "text": "--- File: sample ---\n{\"value\": \"hello\"}\n\n--- End of sample ---"})
				}
				var content []map[string]any
				if len(body.Messages) != 2 {
					t.Fatalf("unexpected messages: %#v", body.Messages)
				}
				if err := json.Unmarshal(body.Messages[1].Content, &content); err != nil {
					t.Fatal(err)
				}
				if body.Messages[1].Role != "user" || !reflect.DeepEqual(content, want) {
					t.Fatalf("unexpected messages: %#v", body.Messages)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n"))}, nil
			})}
			_, err := client.SendCompletions(context.Background(), "read attachment", &CompletionsOptions{DisableTools: true, Attachments: []*FileAttachment{att}})
			if err != nil || calls != 1 {
				t.Fatalf("SendCompletions error = %v, requests = %d; want nil, 1", err, calls)
			}
		})
	}
}

func TestSendCompletions_TextAttachmentFormatting(t *testing.T) {
	for _, tt := range []struct{ name, filename, data, want string }{
		{"ordinary", "notes.txt", "hello\n", "--- File: notes.txt ---\nhello\n\n--- End of notes.txt ---"},
		{"empty", "empty.txt", "", "--- File: empty.txt ---\n\n--- End of empty.txt ---"},
		{"unicode and spaces", "日本語 notes.txt", " café 世界\n\"<>&\" ", "--- File: 日本語 notes.txt ---\n café 世界\n\"<>&\" \n--- End of 日本語 notes.txt ---"},
		{"over 100KB", "large.txt", strings.Repeat("x", 100*1024+1), "--- File: large.txt ---\n" + strings.Repeat("x", 100*1024+1) + "\n--- End of large.txt ---"},
		{"disk", "display name.txt", "disk contents", "--- File: display name.txt ---\ndisk contents\n--- End of display name.txt ---"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			att := &FileAttachment{FileName: tt.filename, MediaType: "text/plain", Data: []byte(tt.data)}
			if tt.name == "disk" {
				att.FilePath = filepath.Join(t.TempDir(), "source.txt")
				if err := os.WriteFile(att.FilePath, att.Data, 0600); err != nil {
					t.Fatal(err)
				}
				att.Data = nil
			}
			client := NewWithCompatibleAPIKey("test-key", "https://compatible.test/v1", "", "")
			calls := 0
			client.httpClient = &http.Client{Transport: completionsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				var body struct {
					Messages []struct {
						Role    string
						Content []map[string]any
					}
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				want := []map[string]any{{"type": "text", "text": "read attachment"}, {"type": "text", "text": tt.want}}
				if len(body.Messages) != 1 || body.Messages[0].Role != "user" || !reflect.DeepEqual(body.Messages[0].Content, want) {
					t.Fatalf("unexpected messages: %#v", body.Messages)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n"))}, nil
			})}
			_, err := client.SendCompletions(context.Background(), "read attachment", &CompletionsOptions{DisableTools: true, OmitExecutionEnvironment: true, Attachments: []*FileAttachment{att}})
			if err != nil || calls != 1 {
				t.Fatalf("error = %v, requests = %d; want nil, 1", err, calls)
			}
		})
	}
}

func TestSendCompletions_TextAttachmentLoadError(t *testing.T) {
	client := NewWithCompatibleAPIKey("test-key", "https://compatible.test/v1", "", "")
	client.httpClient = &http.Client{Transport: completionsRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("request sent despite attachment load failure")
		return nil, nil
	})}
	att := &FileAttachment{FileName: "missing.txt", MediaType: "text/plain", FilePath: filepath.Join(t.TempDir(), "missing.txt")}
	_, err := client.SendCompletions(context.Background(), "read attachment", &CompletionsOptions{DisableTools: true, Attachments: []*FileAttachment{att}})
	if err == nil || !strings.Contains(err.Error(), "load attachment missing.txt: read attachment "+att.FilePath) {
		t.Fatalf("expected contextual loading error, got %v", err)
	}
}

func TestSendCompletionsMistralHighStructuredStream(t *testing.T) {
	fixture, err := os.ReadFile("testdata/mistral_large_4_high.sse")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(fixture)
	}))
	defer srv.Close()
	client := NewWithCompatibleAPIKey("test-key", srv.URL+"/v1", "", "")
	var visible strings.Builder
	_, err = client.SendCompletions(context.Background(), "What is 2+2?", &CompletionsOptions{DisableTools: true, OnText: func(text string) { visible.WriteString(text) }})
	if err != nil {
		t.Fatal(err)
	}
	if got := visible.String(); got != "The answer is 4." {
		t.Fatalf("visible answer = %q", got)
	}
	if got := client.LastCompletionsReasoningContent(); got != "Check the sum. Confirmed." {
		t.Fatalf("reasoning = %q", got)
	}
	transcript := client.LastCompletionsTranscript()
	last := transcript[len(transcript)-1]
	if last.Content != "The answer is 4." || last.ReasoningContent != "Check the sum. Confirmed." {
		t.Fatalf("assistant history = %#v", last)
	}
}

func TestCompletionsStructuredContentKeepsUnknownChunksOutOfAnswer(t *testing.T) {
	client := NewWithCompatibleAPIKey("test-key", "https://example.com/v1", "", "")
	stream := `data: {"choices":[{"delta":{"content":"Answer: ","reasoning_content":"Legacy thought. "}}]}

data: {"choices":[{"delta":{"content":[{"type":"thinking","text":"not an answer","thinking":[{"type":"text","text":"Structured thought."},{"type":"unknown","text":"ignore"}]},{"type":"unknown","text":"ignore"},{"type":"text","text":"done"}]},"finish_reason":"stop"}]}

data: [DONE]

`
	var visible strings.Builder
	result, err := client.parseCompletionsStream(strings.NewReader(stream), func(text string) { visible.WriteString(text) })
	if err != nil {
		t.Fatal(err)
	}
	if visible.String() != "Answer: done" || result.text != "Answer: done" {
		t.Fatalf("answer: streamed=%q result=%q", visible.String(), result.text)
	}
	if result.reasoningContent != "Legacy thought. Structured thought." {
		t.Fatalf("reasoning=%q", result.reasoningContent)
	}
}

func TestCompatibleReasoningAliasesStaySeparate(t *testing.T) {
	for _, compatible := range []bool{false, true} {
		stream := "data: {\"choices\":[{\"delta\":{\"reasoning\":\"alias\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"preferred\",\"reasoning\":\"duplicate\",\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		var text strings.Builder
		result, err := (&Client{}).parseCompletionsStreamWithMode(strings.NewReader(stream), func(s string) { text.WriteString(s) }, nil, compatible)
		if err != nil {
			t.Fatal(err)
		}
		want := "preferred"
		if compatible {
			want = "aliaspreferred"
		}
		if result.reasoningContent != want || text.String() != "answer" {
			t.Fatalf("compatible %v: reasoning=%q text=%q", compatible, result.reasoningContent, text.String())
		}
	}
}

func TestCompletionsUsageOnlyChunks(t *testing.T) {
	for _, choices := range []string{`"choices":[],`, ``, `"choices":[{"delta":null}],`} {
		for _, compatible := range []bool{false, true} {
			stream := "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1}}\n\n" +
				`data: {` + choices + `"usage":{"prompt_tokens":194,"completion_tokens":2,"total_tokens":196,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens_details":{"reasoning_tokens":1}}}` + "\n\n" +
				"data: {\"choices\":[],\"usage\":{}}\n\ndata: [DONE]\n\n"
			var visible strings.Builder
			result, err := (&Client{}).parseCompletionsStreamWithMode(strings.NewReader(stream), func(s string) { visible.WriteString(s) }, nil, compatible)
			if err != nil {
				t.Fatal(err)
			}
			if result.inputTokens != 194 || result.outputTokens != 2 || result.totalTokens != 196 || result.cachedInputTokens != 100 || result.reasoningTokens != 1 {
				t.Fatalf("choices=%q compatible=%v: incorrect usage: %+v", choices, compatible, result)
			}
			if result.text != "Hello" || visible.String() != "Hello" || result.stopReason != "stop" {
				t.Fatalf("usage chunk changed answer or stop reason: %+v, visible=%q", result, visible.String())
			}
		}
	}
}

func TestCompletionsMailboxAtFinish(t *testing.T) {
	for _, limit := range []int{1, 3} {
		calls, checks := 0, 0
		client := NewWithCompatibleAPIKey("key", "https://compatible.test/v1", "", "")
		client.httpClient = &http.Client{Transport: completionsRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			if strings.Count(string(body), "restored mail") != 1 {
				t.Errorf("expected one restored mail: %s", body)
			}
			if strings.Count(string(body), "worker report") != calls {
				t.Fatalf("unexpected request %s", body)
			}
			calls++
			stream := buildSSE([]string{`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`, `[DONE]`})
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream))}, nil
		})}
		client.SetCompletionsHistory([]CompletionsHistoryMessage{{Role: "user", ImageContent: []map[string]any{{"type": "text", "text": "restored mail"}}}})
		box := llmcontracts.MailboxInput{Initial: []llmcontracts.AgentMessage{{Text: "restored mail"}}, AfterResponse: func(context.Context) ([]llmcontracts.AgentMessage, error) {
			checks++
			if checks == 1 {
				return []llmcontracts.AgentMessage{{Text: "worker report"}}, nil
			}
			return nil, nil
		}}
		resp, err := client.SendCompletions(t.Context(), "start", &CompletionsOptions{Model: "fixture", MaxTurns: limit, Mailbox: box})
		if err != nil || resp.Text != "done" || calls != min(2, limit) || checks != min(2, limit-1) {
			t.Fatalf("limit=%d calls=%d checks=%d err=%v", limit, calls, checks, err)
		}
	}
}
