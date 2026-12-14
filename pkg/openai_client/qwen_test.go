package openaiclient

import (
	"context"
	"encoding/json"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestQwen4MaxPreflightCombinedBudget(t *testing.T) {
	opts := &CompletionsOptions{Model: "qwen4-max", ContextWindow: 2000000, MaxOutputTokens: 999999}
	// The byte estimator counts these ASCII payloads conservatively. Both fit
	// a million-token input window alone; only the first leaves output space.
	messages := []completionsMessage{{Role: "user", Content: strings.Repeat("a", 1000000)}}
	if err := ensureCompletionsRequestFits(messages, nil, opts); err != nil {
		t.Fatal(err)
	}
	if opts.ContextWindow != 1000000 || opts.MaxOutputTokens != 262144 {
		t.Fatalf("uncapped options: %+v", opts)
	}
	messages[0].Content = strings.Repeat("a", 3500000)
	if err := ensureCompletionsRequestFits(messages, nil, opts); err == nil {
		t.Fatal("accepted input without reserving output")
	}
}

func TestQwen4MaxBudgetDefaultsAndExactMatch(t *testing.T) {
	opts := &CompletionsOptions{Model: "qwen4-max"}
	normalizeQwen4MaxBudget(opts)
	if opts.MaxOutputTokens != 16384 || opts.ContextWindow != 1000000 {
		t.Fatalf("defaults: %+v", opts)
	}
	if IsQwen4Max("qwen4-max-preview") {
		t.Fatal("preview must not inherit stable model behavior")
	}
}

func TestQwen4MaxSummaryCannotBypassPreflight(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true; w.WriteHeader(400) }))
	defer server.Close()
	client := NewWithCompatibleAPIKey("test", server.URL, "Authorization", "Bearer ")
	ctx := llmcontracts.WithSummarySystemPrompt(context.Background(), "Summarize")
	_, err := client.SendCompletions(ctx, strings.Repeat("a", 3500000), &CompletionsOptions{Model: "qwen4-max", MaxOutputTokens: 262144, DisableTools: true})
	if !llmcontracts.ErrorIs(err, llmcontracts.ErrorContextWindowExceeded) {
		t.Fatalf("expected context rejection, got %v", err)
	}
	if called {
		t.Fatal("oversized summary reached endpoint")
	}
}

func TestQwen4MaxManagedRequestKeepsPortableReasoning(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body["reasoning_effort"] != nil || body["thinking"] != nil {
					t.Errorf("legacy reasoning injected: %s", body)
				}
				var reasoning struct {
					Enabled bool
					Effort  string
				}
				if err := json.Unmarshal(body["reasoning"], &reasoning); err != nil {
					t.Error(err)
				}
				if reasoning.Enabled != enabled || (enabled && reasoning.Effort != "low") || (!enabled && reasoning.Effort != "") {
					t.Errorf("reasoning changed: %+v", reasoning)
				}
				if string(body["max_tokens"]) != "8192" || body["max_completion_tokens"] != nil {
					t.Errorf("managed budget rewritten: %s", body)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			}))
			defer server.Close()
			reasoning := map[string]interface{}{"enabled": enabled}
			if enabled {
				reasoning["effort"] = "low"
			}
			client := NewWithCompatibleAPIKey("test", server.URL+"/v1", "", "")
			_, err := client.SendCompletions(context.Background(), "hello", &CompletionsOptions{Model: "qwen4-max", ManagedInference: true, DisableTools: true, MaxOutputTokens: 8192, ExtraBody: map[string]interface{}{"reasoning": reasoning}})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestQwen4MaxManagedBudgetUsesConfiguredLimits(t *testing.T) {
	opts := &CompletionsOptions{Model: "qwen4-max", ManagedInference: true, ContextWindow: 1500000, MaxOutputTokens: 300000}
	normalizeQwen4MaxBudget(opts)
	if opts.ContextWindow != 1500000 || opts.MaxOutputTokens != 300000 {
		t.Fatalf("managed limits overridden: %+v", opts)
	}
}

func TestQwen4MaxDirectRequestRetainsLegacyReasoning(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if string(body["reasoning_effort"]) != `"high"` || string(body["max_completion_tokens"]) != "8192" || body["max_tokens"] != nil {
			t.Errorf("direct Qwen behavior changed: %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()
	client := NewWithCompatibleAPIKey("test", server.URL+"/v1", "", "")
	if _, err := client.SendCompletions(context.Background(), "hello", &CompletionsOptions{Model: "qwen4-max", DisableTools: true, MaxOutputTokens: 8192}); err != nil {
		t.Fatal(err)
	}
}
