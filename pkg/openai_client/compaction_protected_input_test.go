package openaiclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/stretchr/testify/require"
)

func TestCompactionPreflightPreservesProtectedMessagesAfterRemovingOtherHistory(t *testing.T) {
	for _, oversized := range []string{"objective", "newest"} {
		t.Run(oversized, func(t *testing.T) {
			objective := map[string]any{"type": "message", "role": "user", "content": "Original task instructions"}
			newest := map[string]any{"type": "message", "role": "user", "content": "Newest instructions"}
			target := objective
			if oversized == "newest" {
				target = newest
			}
			target["content"] = []any{
				map[string]any{"type": "input_text", "text": "Fix the menu. " + strings.Repeat("context ", 4000)},
				retentionTestImage(t, "original"),
			}
			protected := []any{objective, newest}
			input := []any{objective,
				map[string]any{"type": "function_call", "call_id": "old-call", "name": "read_file", "arguments": "{}"},
				map[string]any{"type": "function_call_output", "call_id": "old-call", "output": strings.Repeat("old output ", 10000)},
				map[string]any{"type": "message", "role": "user", "content": "Older removable message"},
				newest,
			}
			before, err := json.Marshal(input)
			require.NoError(t, err)
			exactBudget := estimateInputItemsTokens(protected) + 32
			for _, delta := range []int{0, -1} {
				got, err := trimCompactionInputWithOverhead(input, 0, "unknown", contextWindowForSafeInputBudget(exactBudget+delta))
				if delta == 0 {
					require.NoError(t, err)
					require.Equal(t, protected, got, "remove eligible history, keeping both protected messages whole")
				} else {
					require.True(t, llmcontracts.ErrorIs(err, llmcontracts.ErrorCompactionInputInfeasible), "error: %v", err)
					require.Nil(t, got)
				}
				after, err := json.Marshal(input)
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
		})
	}
}

func TestCompactionPreflightDoesNotReplaceInstructionsWithScreenshot(t *testing.T) {
	img := retentionTestImage(t, "original")
	imageTokens := retainedContentTokenCountForOpenAIRemoteCompactionV2(img)
	message := map[string]any{"type": "message", "role": "user", "content": []any{
		map[string]any{"type": "input_text", "text": "Task objective: fix the menu. " + strings.Repeat("context ", 4000)}, img,
	}}
	// Previously the shared truncator kept just the screenshot at this boundary.
	window := 16384 + 1024 + 32 + 256 + imageTokens
	got, err := trimCompactionInputWithOverhead([]any{message}, 0, "unknown", window)
	require.True(t, llmcontracts.ErrorIs(err, llmcontracts.ErrorCompactionInputInfeasible), "error: %v", err)
	require.Nil(t, got)
	require.Contains(t, openAIInputItemsTranscript([]any{message}), "Task objective: fix the menu")
}

func TestOversizedProtectedCompactionUsesExistingErrorWithoutSending(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()
	originalURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = server.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = originalURL }()
	client := newHTTPTestAPIKeyClient("test")
	for _, model := range []string{"unknown-model", "gpt-6-astra"} {
		t.Run(model, func(t *testing.T) {
			input := []any{map[string]any{"type": "message", "role": "user", "content": strings.Repeat("instructions ", 10000)}}
			got, _, err := client.compactAgenticInputItems(context.Background(), input, nil, &AgenticOptions{Model: model, ContextWindow: 20000}, false)
			require.True(t, llmcontracts.ErrorIs(err, llmcontracts.ErrorCompactionInputInfeasible), "error: %v", err)
			require.Nil(t, got)
		})
	}
	require.Zero(t, calls)
}
