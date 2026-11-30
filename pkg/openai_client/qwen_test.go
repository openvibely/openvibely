package openaiclient

import (
	"context"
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
