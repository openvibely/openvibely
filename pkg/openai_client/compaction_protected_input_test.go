package openaiclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/stretchr/testify/assert"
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
				require.NoError(t, err)
				require.Equal(t, protected, got, "keep protected messages whole even when the estimate exceeds the budget")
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
	require.NoError(t, err)
	require.Equal(t, []any{message}, got)
	require.Contains(t, openAIInputItemsTranscript(got), "Task objective: fix the menu")
}

func TestOversizedProtectedCompactionDefersToProvider(t *testing.T) {
	for _, model := range []string{"unknown-model", "gpt-6-astra"} {
		for _, window := range []int{4096, 20000} {
			for _, accepted := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/window=%d/accepted=%v", model, window, accepted), func(t *testing.T) {
					objective := map[string]any{"type": "message", "role": "user", "content": []any{
						map[string]any{"type": "input_text", "text": strings.Repeat("instructions ", 10000)}, retentionTestImage(t, "original"),
					}}
					latest := map[string]any{"type": "message", "role": "user", "content": "Latest instructions"}
					input := []any{objective,
						map[string]any{"type": "function_call", "call_id": "old", "name": "read_file", "arguments": "{}"},
						map[string]any{"type": "function_call_output", "call_id": "old", "output": "old output"},
						map[string]any{"type": "message", "role": "user", "content": "old removable message"}, latest}
					calls := 0
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls++
						var body map[string]any
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Error(err)
							w.WriteHeader(400)
							return
						}
						expected := []any{objective, latest}
						if model == "gpt-6-astra" {
							expected = append(expected, map[string]any{"type": "compaction_trigger"})
						}
						if !assert.Equal(t, expected, body["input"]) {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						if !accepted {
							w.WriteHeader(http.StatusBadRequest)
							fmt.Fprint(w, `{"error":{"message":"maximum context length exceeded","code":"context_length_exceeded"}}`)
							return
						}
						if model == "gpt-6-astra" {
							w.Header().Set("Content-Type", "text/event-stream")
							fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"summary\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"compact\",\"status\":\"completed\"}}\n\n")
						} else {
							fmt.Fprint(w, `{"output":[{"type":"compaction","encrypted_content":"summary"}]}`)
						}
					}))
					defer server.Close()
					originalURL := OpenAIAPIBaseURL
					OpenAIAPIBaseURL = server.URL + "/v1/"
					defer func() { OpenAIAPIBaseURL = originalURL }()
					client := newHTTPTestAPIKeyClient("test")
					defer client.CloseResponsesTransport()
					got, _, err := client.compactAgenticInputItems(context.Background(), input, nil, &AgenticOptions{Model: model, ContextWindow: window}, false)
					if accepted {
						require.NoError(t, err)
						require.NotEmpty(t, got)
					} else {
						category := llmcontracts.ErrorCompactionInputInfeasible
						if model == "gpt-6-astra" {
							// The Responses HTTP transport reports non-2xx failures
							// through the existing generic native-compaction category.
							category = llmcontracts.ErrorNativeCompactionFailed
						}
						require.True(t, llmcontracts.ErrorIs(err, category), "error: %v", err)
						require.Nil(t, got)
					}
					require.Equal(t, 1, calls, "send once and use the existing provider error handling")
				})
			}
		}
	}
}
