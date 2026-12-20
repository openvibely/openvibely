package openaiclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

// Keep every fragment, including repeated indexes, signatures and opaque fields.
// Preserve the streamed sequence in arrival order.
var reasoningReplayFixture = []json.RawMessage{
	json.RawMessage(`{"type":"reasoning.text","index":0,"text":"Read ","signature":null,"format":"anthropic-claude-v1"}`),
	json.RawMessage(`{"type":"reasoning.text","index":0,"text":"the file.","signature":"sig-"}`),
	json.RawMessage(`{"type":"reasoning.text","index":0,"signature":"tail","future":{"n":9007199254740993}}`),
	json.RawMessage(`{"type":"reasoning.encrypted","index":1,"id":"opaque","data":"encrypted-data"}`),
}

func assertReasoningDetails(t *testing.T, got, want []json.RawMessage) {
	t.Helper()
	// Compare JSON semantically without converting opaque numbers to float64.
	decode := func(v []json.RawMessage) any {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		d := json.NewDecoder(strings.NewReader(string(b)))
		d.UseNumber()
		var out any
		if err = d.Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if !reflect.DeepEqual(decode(got), decode(want)) {
		t.Fatalf("reasoning details changed: got %s, want %s", got, want)
	}
}

func TestManagedCompletionsReasoningDetailsToolRoundTripAndResume(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		var body struct{ Messages []CompletionsHistoryMessage }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			for _, block := range reasoningReplayFixture {
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_details\":[%s]}}]}\n\n", block)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		found := false
		for i, m := range body.Messages {
			if m.Role == "assistant" && len(m.ToolCalls) > 0 {
				assertReasoningDetails(t, m.ReasoningDetails, reasoningReplayFixture)
				if i+1 >= len(body.Messages) || body.Messages[i+1].ToolCallID != "call_1" {
					t.Error("tool result missing after assistant reasoning")
				}
				found = true
			}
		}
		if !found {
			t.Error("assistant tool message missing")
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	client := NewWithCompatibleAPIKey("test", srv.URL+"/v1", "", "")
	opts := &CompletionsOptions{
		ManagedInference: true, SkipDefaultTools: true,
		ExtraTools: []ToolDefinition{{Type: "function", Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
			return "file contents", false, nil
		},
	}
	if _, err := client.SendCompletions(context.Background(), "read file", opts); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests: %d", requests.Load())
	}
	transcript := client.LastCompletionsTranscript()
	raw, err := json.Marshal(transcript)
	if err != nil {
		t.Fatal(err)
	}
	// Exercise both legacy JSON and current immutable transcript rows on resume.
	var rows []json.RawMessage
	if err = json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	for _, replay := range []models.ExecutionReplayMessage{
		{TranscriptJSON: string(raw)},
		{Rows: &models.ReplayRows{Format: "array", Items: rows}},
	} {
		history, err := PrepareCompletionsHistory(replay)
		if err != nil {
			t.Fatal(err)
		}
		resumed := NewWithCompatibleAPIKey("test", srv.URL+"/v1", "", "")
		resumed.SetPreparedCompletionsHistory(history)
		if _, err = resumed.SendCompletions(context.Background(), "continue", &CompletionsOptions{ManagedInference: true, DisableTools: true}); err != nil {
			t.Fatal(err)
		}
	}
	// Recovery must carry the same blocks after a failed continuation.
	recovered := client.ConversationError(errors.New("interrupted"))
	var failure *ConversationError
	if !errors.As(recovered, &failure) {
		t.Fatalf("missing recovery snapshot: %v", recovered)
	}
	saved, err := failure.RecoveryRows()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range saved {
		m, err := DecodeCompletionsReplay(row)
		if err != nil {
			t.Fatal(err)
		}
		if len(m.ToolCalls) > 0 {
			assertReasoningDetails(t, m.ReasoningDetails, reasoningReplayFixture)
			found = true
		}
	}
	if !found {
		t.Fatal("recovery lost assistant tool message")
	}
	// Callers cannot mutate durable client history through the returned slices.
	for i := range transcript {
		if len(transcript[i].ReasoningDetails) > 0 {
			transcript[i].ReasoningDetails[0][0] = '!'
		}
	}
	for _, m := range client.LastCompletionsTranscript() {
		if len(m.ToolCalls) > 0 {
			assertReasoningDetails(t, m.ReasoningDetails, reasoningReplayFixture)
		}
	}
}

func TestReasoningDetailsReplayEstimateAndIsolation(t *testing.T) {
	m := CompletionsHistoryMessage{Role: "assistant", Content: "", ReasoningDetails: cloneReasoningDetails(reasoningReplayFixture)}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeCompletionsReplay(raw)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.wireReplay() == nil {
		t.Fatal("reasoning_details disables immutable replay")
	}
	withDetails := PreparedCompletionsMessages([]CompletionsHistoryMessage{decoded}).EstimatedTokens()
	without := decoded
	without.ReasoningDetails = nil
	if withDetails <= PreparedCompletionsMessages([]CompletionsHistoryMessage{without}).EstimatedTokens() {
		t.Fatal("reasoning omitted from context estimate")
	}
	decoded.ReasoningDetails[0][0] = '!'
	if decoded.wireReplay() != nil {
		t.Fatal("modified reasoning reused stale wire snapshot")
	}
	assertReasoningDetails(t, m.ReasoningDetails, reasoningReplayFixture)
}

func TestReasoningDetailsCompatibleOnlyAndOptional(t *testing.T) {
	client := NewWithCompatibleAPIKey("test", "https://example.test/v1", "", "")
	stream := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":\"answer\",\"reasoning_details\":[%s]},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", reasoningReplayFixture[0])
	for _, compatible := range []bool{true, false} {
		result, err := client.parseCompletionsStreamWithMode(strings.NewReader(stream), nil, nil, compatible)
		if err != nil {
			t.Fatal(err)
		}
		if result.text != "answer" {
			t.Fatal("reasoning changed visible text")
		}
		if compatible {
			assertReasoningDetails(t, result.reasoningDetails, reasoningReplayFixture[:1])
		} else if len(result.reasoningDetails) != 0 {
			t.Fatal("extension captured for first-party OpenAI")
		}
	}
	raw, err := json.Marshal(CompletionsHistoryMessage{Role: "assistant", Content: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "reasoning_details") {
		t.Fatal("absent extension serialized")
	}
}
