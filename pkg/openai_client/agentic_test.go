package openaiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/openvibely/openvibely/internal/httpretry"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/llm/tokenestimate"
	"github.com/openvibely/openvibely/internal/testutil/retrytest"
	"github.com/stretchr/testify/require"
)

// buildSSE constructs a server-sent events stream from JSON data lines.
func buildSSE(events []string) string {
	var sb strings.Builder
	for _, evt := range events {
		fmt.Fprintf(&sb, "data: %s\n\n", evt)
	}
	return sb.String()
}

func TestExecuteOpenAIToolTasksMakesRequestUserInputExclusive(t *testing.T) {
	var executed []string
	opts := &AgenticOptions{ToolExecutor: func(_ context.Context, name string, _ json.RawMessage) (string, bool, error) {
		executed = append(executed, name)
		return "ok", false, nil
	}}
	tasks := []openAIToolExecutionTask{
		{call: toolCallInfo{Name: "create_task"}},
		{call: toolCallInfo{Name: "request_user_input"}},
	}
	results := executeOpenAIToolTasks(context.Background(), opts, tasks)
	if len(executed) != 1 || executed[0] != "request_user_input" {
		t.Fatalf("executed tools = %v, want only request_user_input", executed)
	}
	if !results[0].isError || results[1].isError {
		t.Fatalf("unexpected results: %#v", results)
	}
}

func TestParseAgenticStream_TextOnly(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_text.delta","delta":"Hello"}`,
		`{"type":"response.output_text.delta","delta":" world"}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello world"}]}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
	})

	var collected strings.Builder
	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), func(text string) {
		collected.WriteString(text)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if result.model != "gpt-5.3-codex" {
		t.Errorf("model = %q, want gpt-5.3-codex", result.model)
	}
	if result.inputTokens != 10 {
		t.Errorf("inputTokens = %d, want 10", result.inputTokens)
	}
	if result.outputTokens != 5 {
		t.Errorf("outputTokens = %d, want 5", result.outputTokens)
	}
	if collected.String() != "Hello world" {
		t.Errorf("collected text = %q, want %q", collected.String(), "Hello world")
	}
	if result.text != "Hello world" {
		t.Errorf("result.text = %q, want %q", result.text, "Hello world")
	}
	if len(result.toolCalls) != 0 {
		t.Errorf("expected 0 tool calls, got %d", len(result.toolCalls))
	}
}

func TestParseAgenticStream_PreservesEncryptedReasoningForNextTurn(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","encrypted_content":"encrypted-state","summary":[]}}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"call_1","type":"function_call","call_id":"call_1","name":"read_file","arguments":"{}"}}`,
		`{"type":"response.completed","response":{"status":"completed","model":"gpt-5.6-luna"}}`,
	})

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), nil, nil)
	if err != nil {
		t.Fatalf("parseAgenticStream: %v", err)
	}
	if len(result.outputItems) != 2 {
		t.Fatalf("outputItems = %#v, want reasoning and function call", result.outputItems)
	}
	reasoning, _ := result.outputItems[0].(map[string]any)
	if reasoning["type"] != "reasoning" || reasoning["encrypted_content"] != "encrypted-state" {
		t.Fatalf("reasoning output item = %#v", reasoning)
	}
}

func TestStatelessOAuthOutputItemsDropsUnencryptedReasoning(t *testing.T) {
	items := []any{
		map[string]any{"id": "rs_missing", "type": "reasoning", "summary": []any{}},
		map[string]any{"id": "rs_encrypted", "type": "reasoning", "encrypted_content": "opaque-state"},
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "echo", "arguments": "{}"},
	}
	filtered := statelessOAuthOutputItems(items)
	if len(filtered) != 2 {
		t.Fatalf("filtered items = %#v, want encrypted reasoning and function call", filtered)
	}
	reasoning, _ := filtered[0].(map[string]any)
	if reasoning["id"] != "rs_encrypted" {
		t.Fatalf("reasoning item = %#v", reasoning)
	}
}

func TestSendAgentic_APIKeyResponsesLiteDoesNotReplayUnencryptedReasoning(t *testing.T) {
	requests := make(chan map[string]any, 2)
	var turns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		requests <- request
		w.Header().Set("Content-Type", "text/event-stream")
		if turns.Add(1) == 1 {
			_, _ = w.Write([]byte(buildSSE([]string{
				`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_temporary","type":"reasoning","summary":[]}}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"call_1","name":"echo","arguments":"{}"}}`,
				`{"type":"response.completed","response":{"status":"completed","model":"gpt-5.6-sol"}}`,
			})))
			return
		}
		_, _ = w.Write([]byte(buildSSE([]string{
			`{"type":"response.output_text.delta","delta":"done"}`,
			`{"type":"response.completed","response":{"status":"completed","model":"gpt-5.6-sol"}}`,
		})))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("test-key")
	client.responsesTransportState.websocketDisabled.Store(true)
	resp, err := client.SendAgentic(context.Background(), "use echo", &AgenticOptions{
		Model:            "gpt-5.6-sol",
		SkipDefaultTools: true,
		ExtraTools:       []ToolDefinition{{Type: "function", Name: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolExecutor: func(_ context.Context, _ string, _ json.RawMessage) (string, bool, error) {
			return "echoed", false, nil
		},
		MaxTurns: 2,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "done" {
		t.Fatalf("Text = %q, want done", resp.Text)
	}
	<-requests
	second := <-requests
	input, _ := second["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] == "reasoning" {
			t.Fatalf("second request replayed temporary reasoning item: %#v", item)
		}
	}
}

func TestSendAgentic_LocalSteeringWaitsForSamplingAndTools(t *testing.T) {
	firstResponseStarted := make(chan struct{})
	releaseFirstResponse := make(chan struct{})
	firstResponseCanceled := make(chan struct{})
	secondRequest := make(chan map[string]any, 1)
	var turns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if turns.Add(1) == 1 {
			close(firstResponseStarted)
			select {
			case <-releaseFirstResponse:
			case <-r.Context().Done():
				close(firstResponseCanceled)
				return
			}
			_, _ = w.Write([]byte(buildSSE([]string{
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_steer","name":"echo","arguments":"{}"}}`,
				`{"type":"response.output_text.delta","delta":"sampling"}`,
				`{"type":"response.completed","response":{"id":"resp_first","status":"completed","model":"gpt-test"}}`,
			})))
			return
		}
		secondRequest <- request
		_, _ = w.Write([]byte(buildSSE([]string{
			`{"type":"response.output_text.delta","delta":"done after steer"}`,
			`{"type":"response.completed","response":{"id":"resp_done","status":"completed","model":"gpt-test"}}`,
		})))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	toolRan := make(chan struct{}, 1)
	client := newHTTPTestAPIKeyClient("test-key")
	client.responsesTransportState.websocketDisabled.Store(true)
	var steeringClaimed atomic.Bool
	resultCh := make(chan *AgenticResponse, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := client.SendAgentic(context.Background(), "original request", &AgenticOptions{
			Model:            "gpt-test",
			MaxTurns:         2,
			SkipDefaultTools: true,
			ExtraTools:       []ToolDefinition{{Type: "function", Name: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}},
			OnToolBoundarySteering: func(context.Context) (string, error) {
				if steeringClaimed.CompareAndSwap(false, true) {
					return "new direction", nil
				}
				return "", nil
			},
			ToolExecutor: func(toolCtx context.Context, _ string, _ json.RawMessage) (string, bool, error) {
				if err := toolCtx.Err(); err != nil {
					return "", true, fmt.Errorf("tool inherited sampling cancellation: %w", err)
				}
				toolRan <- struct{}{}
				return "tool completed", false, nil
			},
		})
		resultCh <- resp
		errCh <- err
	}()

	select {
	case <-firstResponseStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first response did not start")
	}
	select {
	case <-firstResponseCanceled:
		t.Fatal("steering canceled active model sampling")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseFirstResponse)

	select {
	case <-toolRan:
	case <-time.After(2 * time.Second):
		t.Fatal("completed tool call was not drained after steering")
	}
	if err := <-errCh; err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	resp := <-resultCh
	if resp == nil || !strings.HasSuffix(resp.Text, "done after steer") {
		t.Fatalf("response = %#v, want continued steered response", resp)
	}

	request := <-secondRequest
	input, _ := request["input"].([]any)
	var sawCall, sawOutput, sawSteering bool
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		switch item["type"] {
		case "function_call":
			sawCall = item["call_id"] == "call_steer"
		case "function_call_output":
			sawOutput = item["call_id"] == "call_steer"
		case "message":
			sawSteering = item["role"] == "user" && item["content"] == "new direction"
		}
	}
	if !sawCall || !sawOutput || !sawSteering {
		t.Fatalf("continued input missing call/output/steer: %#v", input)
	}
}

func TestSendAgentic_LocalSteeringKeepsEveryQueuedInstruction(t *testing.T) {
	requestStarted := make(chan int, 3)
	requests := make(chan map[string]any, 3)
	var turns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		turn := int(turns.Add(1))
		requests <- request
		w.Header().Set("Content-Type", "text/event-stream")
		requestStarted <- turn
		text := "continuing"
		if turn == 3 {
			text = "done"
		}
		_, _ = w.Write([]byte(buildSSE([]string{
			fmt.Sprintf(`{"type":"response.output_text.delta","delta":%q}`, text),
			fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","status":"completed","model":"gpt-test"}}`, turn),
		})))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	steers := []string{"first correction", "second correction"}
	var claimed atomic.Int32
	client := newHTTPTestAPIKeyClient("test-key")
	client.responsesTransportState.websocketDisabled.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := client.SendAgentic(context.Background(), "original request", &AgenticOptions{
			Model:            "gpt-test",
			MaxTurns:         1,
			SkipDefaultTools: true,
			OnLocalSteering: func(context.Context) (LocalSteeringInput, error) {
				index := int(claimed.Add(1)) - 1
				if index >= len(steers) {
					return LocalSteeringInput{}, nil
				}
				return LocalSteeringInput{Text: steers[index]}, nil
			},
		})
		done <- err
	}()

	for wantTurn := 1; wantTurn <= 2; wantTurn++ {
		select {
		case gotTurn := <-requestStarted:
			if gotTurn != wantTurn {
				t.Fatalf("started turn %d, want %d", gotTurn, wantTurn)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("request %d did not start", wantTurn)
		}
	}
	select {
	case gotTurn := <-requestStarted:
		if gotTurn != 3 {
			t.Fatalf("started turn %d, want 3", gotTurn)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("final request did not start")
	}
	if err := <-done; err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	<-requests
	<-requests
	finalRequest := <-requests
	input, _ := finalRequest["input"].([]any)
	var sawFirst, sawSecond bool
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] != "message" || item["role"] != "user" {
			continue
		}
		sawFirst = sawFirst || item["content"] == "first correction"
		sawSecond = sawSecond || item["content"] == "second correction"
	}
	if !sawFirst || !sawSecond {
		t.Fatalf("final request dropped a steering instruction: %#v", input)
	}
}

func TestSendAgentic_LocalSteeringCarriesStructuredAttachments(t *testing.T) {
	requestStarted := make(chan struct{}, 1)
	secondRequest := make(chan map[string]any, 1)
	var turns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if turns.Add(1) == 1 {
			requestStarted <- struct{}{}
			_, _ = w.Write([]byte(buildSSE([]string{
				`{"type":"response.completed","response":{"id":"resp_first","status":"completed","model":"gpt-test"}}`,
			})))
			return
		}
		secondRequest <- request
		_, _ = w.Write([]byte(buildSSE([]string{
			`{"type":"response.output_text.delta","delta":"done"}`,
			`{"type":"response.completed","response":{"id":"resp_done","status":"completed","model":"gpt-test"}}`,
		})))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	attachment, err := NewFileAttachmentFromBytes("steer.png", "image/png", []byte("image bytes"))
	if err != nil {
		t.Fatal(err)
	}
	client := newHTTPTestAPIKeyClient("test-key")
	client.responsesTransportState.websocketDisabled.Store(true)
	var claimed atomic.Bool
	done := make(chan error, 1)
	go func() {
		_, sendErr := client.SendAgentic(context.Background(), "original request", &AgenticOptions{
			Model:            "gpt-test",
			MaxTurns:         1,
			SkipDefaultTools: true,
			OnLocalSteering: func(context.Context) (LocalSteeringInput, error) {
				if !claimed.CompareAndSwap(false, true) {
					return LocalSteeringInput{}, nil
				}
				return LocalSteeringInput{Text: "look at this", Attachments: []*FileAttachment{attachment}}, nil
			},
		})
		done <- sendErr
	}()

	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first response did not start")
	}
	if err := <-done; err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	request := <-secondRequest
	input, _ := request["input"].([]any)
	var sawText, sawImage bool
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] != "message" || item["role"] != "user" {
			continue
		}
		content, _ := item["content"].([]any)
		for _, rawBlock := range content {
			block, _ := rawBlock.(map[string]any)
			sawText = sawText || block["type"] == "input_text" && block["text"] == "look at this"
			sawImage = sawImage || block["type"] == "input_image" && strings.HasPrefix(fmt.Sprint(block["image_url"]), "data:image/png;base64,")
		}
	}
	if !sawText || !sawImage {
		t.Fatalf("structured steering input missing text or image: %#v", input)
	}
}

func TestSendAgentic_WebsocketQueuesLocalSteeringUntilResponseCompletes(t *testing.T) {
	for _, model := range []string{"gpt-5.5", "gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol"} {
		for _, oauth := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/oauth=%v", model, oauth), func(t *testing.T) { testWebsocketLocalSteering(t, model, oauth) })
		}
	}
}

func testWebsocketLocalSteering(t *testing.T, model string, oauth bool) {
	var committed atomic.Bool
	responseStarted := make(chan struct{})
	releaseResponse := make(chan struct{})
	secondRequest := make(chan map[string]any, 1)
	var connections atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept websocket: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		if _, _, err = conn.Read(r.Context()); err != nil {
			t.Errorf("read first request: %v", err)
			return
		}
		if err = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_first"}}`)); err != nil {
			t.Errorf("write response.created: %v", err)
			return
		}
		close(responseStarted)
		<-releaseResponse
		for _, event := range []string{
			`{"type":"response.output_text.delta","delta":"first answer"}`,
			`{"type":"response.completed","response":{"id":"resp_first","status":"completed","model":"gpt-5.5"}}`,
		} {
			if err = conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
				t.Errorf("write first response: %v", err)
				return
			}
		}
		_, data, err := conn.Read(r.Context())
		if err != nil {
			t.Errorf("read steered request: %v", err)
			return
		}
		var request map[string]any
		if err = json.Unmarshal(data, &request); err != nil {
			t.Errorf("decode steered request: %v", err)
			return
		}
		secondRequest <- request
		if !committed.Load() {
			t.Error("steering was sent before its history was recorded")
		}
		for _, event := range []string{
			`{"type":"response.output_text.delta","delta":" after steer"}`,
			`{"type":"response.completed","response":{"id":"resp_second","status":"completed","model":"gpt-5.5"}}`,
		} {
			if err = conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
				t.Errorf("write second response: %v", err)
				return
			}
		}
	}))
	defer srv.Close()

	original, originalOAuth := OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL
	OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL = srv.URL, srv.URL
	defer func() { OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL = original, originalOAuth }()

	var pending atomic.Bool
	var claimed atomic.Bool
	client := NewWithAPIKey("sk-test")
	if oauth {
		client = NewWithOAuthToken(testOAuthJWT("org_test"), "refresh", time.Now().Add(2*time.Hour).UnixMilli(), "org_test")
	}
	defer client.responsesTransportState.Close()
	done := make(chan struct {
		response *AgenticResponse
		err      error
	}, 1)
	go func() {
		response, sendErr := client.SendAgentic(context.Background(), "original", &AgenticOptions{
			Model:            model,
			MaxTurns:         1,
			SkipDefaultTools: true,
			OnLocalSteering: func(context.Context) (LocalSteeringInput, error) {
				if pending.Load() && claimed.CompareAndSwap(false, true) {
					return LocalSteeringInput{Text: "new direction", Commit: func(_ context.Context, history []any) error {
						if len(history) == 0 {
							return errors.New("empty steering history")
						}
						committed.Store(true)
						return nil
					}}, nil
				}
				return LocalSteeringInput{}, nil
			},
		})
		done <- struct {
			response *AgenticResponse
			err      error
		}{response: response, err: sendErr}
	}()

	select {
	case <-responseStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first websocket response did not start")
	}
	pending.Store(true)
	select {
	case request := <-secondRequest:
		t.Fatalf("steering started a request before the active response completed: %#v", request)
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseResponse)

	result := <-done
	if result.err != nil {
		t.Fatalf("SendAgentic: %v", result.err)
	}
	if result.response == nil || result.response.Text != "first answer after steer" {
		t.Fatalf("response = %#v", result.response)
	}
	request := <-secondRequest
	if request["type"] != "response.create" || request["model"] != model {
		t.Fatalf("steered request type/model = %v/%v", request["type"], request["model"])
	}
	input, _ := request["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("steered incremental input = %#v", input)
	}
	message, _ := input[0].(map[string]any)
	if message["role"] != "user" || message["content"] != "new direction" {
		t.Fatalf("steered input = %#v", message)
	}
	if connections.Load() != 1 {
		t.Fatalf("websocket connections = %d, want 1", connections.Load())
	}
}

func TestSendAgentic_WebsocketRefreshesToolsBeforeSteeredContinuation(t *testing.T) {
	secondRequest := make(chan map[string]any, 1)
	var refreshes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept websocket: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for turn := 1; turn <= 2; turn++ {
			_, data, readErr := conn.Read(r.Context())
			if readErr != nil {
				t.Errorf("read request %d: %v", turn, readErr)
				return
			}
			var request map[string]any
			if err := json.Unmarshal(data, &request); err != nil {
				t.Errorf("decode request %d: %v", turn, err)
				return
			}
			if turn == 2 {
				secondRequest <- request
			}
			for _, event := range []string{
				fmt.Sprintf(`{"type":"response.created","response":{"id":"resp_%d"}}`, turn),
				fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","status":"completed","model":"gpt-5.5"}}`, turn),
			} {
				if err := conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
					t.Errorf("write response %d: %v", turn, err)
					return
				}
			}
		}
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	var claimed atomic.Bool
	client := NewWithAPIKey("sk-test")
	_, err := client.SendAgentic(context.Background(), "original", &AgenticOptions{
		Model:            "gpt-5.5",
		MaxTurns:         1,
		SkipDefaultTools: true,
		OnLocalSteering: func(context.Context) (LocalSteeringInput, error) {
			if claimed.CompareAndSwap(false, true) {
				return LocalSteeringInput{Text: "use the newly available tool"}, nil
			}
			return LocalSteeringInput{}, nil
		},
		OnSteeringToolRefresh: func(context.Context) (AgenticToolSnapshot, error) {
			refreshes.Add(1)
			return AgenticToolSnapshot{
				SkipDefaultTools: true,
				ExtraTools: []ToolDefinition{{
					Type: "function", Name: "late_tool", Parameters: json.RawMessage(`{"type":"object"}`),
				}},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if refreshes.Load() != 1 {
		t.Fatalf("tool refreshes = %d, want 1", refreshes.Load())
	}
	request := <-secondRequest
	tools, _ := request["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "late_tool" {
		t.Fatalf("steered continuation tools = %#v", tools)
	}
}

func TestExecuteOpenAIToolTasksExposesLocalSteeringWakeup(t *testing.T) {
	wakeup := make(chan struct{})
	close(wakeup)
	results := executeOpenAIToolTasks(context.Background(), &AgenticOptions{
		LocalSteeringWakeup: wakeup,
		ToolExecutor: func(ctx context.Context, _ string, _ json.RawMessage) (string, bool, error) {
			select {
			case <-llmcontracts.MidTurnSteeringWakeupFromContext(ctx):
				return "Wait interrupted by new input.", false, nil
			default:
				return "", true, errors.New("missing steering wakeup")
			}
		},
	}, []openAIToolExecutionTask{{call: toolCallInfo{Name: "wait_agent"}}})
	if len(results) != 1 || results[0].isError || results[0].output != "Wait interrupted by new input." {
		t.Fatalf("wait result = %#v", results)
	}
}

func TestSendAgentic_ResponsesLiteWebsocketPreservesToolAndQueuedSteeringMessages(t *testing.T) {
	secondRequest := make(chan map[string]any, 1)
	var connections atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept websocket: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		if _, _, err = conn.Read(r.Context()); err != nil {
			t.Errorf("read first request: %v", err)
			return
		}
		for _, event := range []string{
			`{"type":"response.created","response":{"id":"resp_tool"}}`,
			`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"echo","arguments":"{}"}}`,
			`{"type":"response.completed","response":{"id":"resp_tool","status":"completed","model":"gpt-5.6-sol"}}`,
		} {
			if err = conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
				t.Errorf("write first response: %v", err)
				return
			}
		}
		_, data, err := conn.Read(r.Context())
		if err != nil {
			t.Errorf("read continuation request: %v", err)
			return
		}
		var request map[string]any
		if err = json.Unmarshal(data, &request); err != nil {
			t.Errorf("decode continuation request: %v", err)
			return
		}
		secondRequest <- request
		for _, event := range []string{
			`{"type":"response.output_text.delta","delta":"done"}`,
			`{"type":"response.completed","response":{"id":"resp_done","status":"completed","model":"gpt-5.6-sol"}}`,
		} {
			if err = conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
				t.Errorf("write continuation response: %v", err)
				return
			}
		}
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := NewWithAPIKey("sk-test")
	var claimed atomic.Bool
	response, err := client.SendAgentic(context.Background(), "original", &AgenticOptions{
		Model:            "gpt-5.6-sol",
		MaxTurns:         1,
		SkipDefaultTools: true,
		ExtraTools:       []ToolDefinition{{Type: "function", Name: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
			return "tool output", false, nil
		},
		OnLocalSteering: func(context.Context) (LocalSteeringInput, error) {
			if !claimed.CompareAndSwap(false, true) {
				return LocalSteeringInput{}, nil
			}
			return LocalSteeringInput{Messages: []LocalSteeringMessage{{Text: "first correction"}, {Text: "second correction"}}}, nil
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if response.Text != "done" {
		t.Fatalf("response text = %q, want done", response.Text)
	}
	request := <-secondRequest
	input, _ := request["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("continuation input = %#v, want tool output and two user messages", input)
	}
	output, _ := input[0].(map[string]any)
	first, _ := input[1].(map[string]any)
	second, _ := input[2].(map[string]any)
	if output["type"] != "function_call_output" || output["call_id"] != "call_1" ||
		first["role"] != "user" || first["content"] != "first correction" ||
		second["role"] != "user" || second["content"] != "second correction" {
		t.Fatalf("continuation input lost order or boundaries: %#v", input)
	}
	if connections.Load() != 1 {
		t.Fatalf("websocket connections = %d, want 1", connections.Load())
	}
}

func TestCompactAgenticInputItems_OAuthLunaUsesResponsesLiteContract(t *testing.T) {
	var gotHeader string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Fatalf("path = %q, want /responses", r.URL.Path)
		}
		gotHeader = r.Header.Get("x-openai-internal-codex-responses-lite")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode compaction body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"summary\"}}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_compact\",\"status\":\"completed\",\"model\":\"gpt-5.6-luna\",\"usage\":{\"input_tokens\":9,\"output_tokens\":2}}}\n\n",
		))
	}))
	defer srv.Close()

	original := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL
	defer func() { OpenAIChatGPTAPIBaseURL = original }()

	client := NewWithOAuthToken(testOAuthJWT("org_test"), "refresh", time.Now().Add(2*time.Hour).UnixMilli(), "org_test")
	client.responsesTransportState.websocketDisabled.Store(true)
	items := []any{map[string]any{"type": "message", "role": "user", "content": "hello"}}
	compactedItems, summary, err := client.compactAgenticInputItems(context.Background(), items, DefaultTools(), &AgenticOptions{
		Model:           "gpt-5.6-luna",
		ReasoningEffort: "max",
	}, true)
	if err != nil {
		t.Fatalf("compactAgenticInputItems: %v", err)
	}
	if gotHeader != "true" {
		t.Fatalf("Responses Lite header = %q, want true", gotHeader)
	}
	reasoning, _ := gotBody["reasoning"].(map[string]any)
	if reasoning["context"] != "all_turns" || reasoning["effort"] != "max" {
		t.Fatalf("reasoning = %#v", reasoning)
	}
	if got, ok := gotBody["store"].(bool); !ok || got {
		t.Fatalf("store = %#v, want false", gotBody["store"])
	}
	if _, ok := gotBody["max_output_tokens"]; ok {
		t.Fatalf("max_output_tokens should be omitted for OAuth requests")
	}
	if parallel, ok := gotBody["parallel_tool_calls"].(bool); !ok || parallel {
		t.Fatalf("parallel_tool_calls = %#v, want false", gotBody["parallel_tool_calls"])
	}
	input := gotBody["input"].([]any)
	trigger, ok := input[len(input)-1].(map[string]any)
	if !ok || trigger["type"] != "compaction_trigger" {
		t.Fatalf("last compaction input = %#v, want compaction_trigger", input[len(input)-1])
	}
	if len(compactedItems) < 1 {
		t.Fatalf("compacted item count = %d, want at least 1", len(compactedItems))
	}
	compaction, ok := compactedItems[len(compactedItems)-1].(map[string]any)
	if !ok || compaction["type"] != "compaction" {
		t.Fatalf("last compacted item = %#v, want compaction", compactedItems[len(compactedItems)-1])
	}
	if summary != "" {
		t.Fatalf("opaque encrypted compaction content must not be exposed as a text summary: %q", summary)
	}
}

func TestCompactAgenticInputItems_APIKeySolUsesResponsesLiteTransport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Errorf("path = %q, want /v1/responses", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Fatalf("Authorization = %q", got)
		}
		if got := r.Header.Get("x-openai-internal-codex-responses-lite"); got != "true" {
			t.Fatalf("Responses Lite header = %q, want true", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		input := body["input"].([]any)
		if input[len(input)-1].(map[string]any)["type"] != "compaction_trigger" {
			t.Error("Responses Lite request omitted compaction_trigger")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"summary\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"compact\",\"status\":\"completed\"}}\n\n"))
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := NewWithAPIKey("sk-test")
	client.responsesTransportState.websocketDisabled.Store(true)
	items := []any{map[string]any{"type": "message", "role": "user", "content": "hello"}}
	_, _, err := client.compactAgenticInputItems(context.Background(), items, DefaultTools(), &AgenticOptions{
		Model: "gpt-5.6-sol",
	}, false)
	if err != nil {
		t.Fatalf("compactAgenticInputItems: %v", err)
	}
}

func TestCompactAgenticInputItems_APIKeyGPT55UsesCompactionTrigger(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Fatalf("path = %q, want /v1/responses", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"summary\"}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"compact\",\"status\":\"completed\",\"model\":\"gpt-5.5\"}}\n\n"))
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := NewWithAPIKey("sk-test")
	client.responsesTransportState.websocketDisabled.Store(true)
	items := []any{map[string]any{"type": "message", "role": "user", "content": "hello"}}
	if _, _, err := client.compactAgenticInputItems(context.Background(), items, nil, &AgenticOptions{Model: "gpt-5.5"}, false); err != nil {
		t.Fatalf("compactAgenticInputItems: %v", err)
	}
	input, _ := gotBody["input"].([]any)
	if len(input) == 0 || input[len(input)-1].(map[string]any)["type"] != "compaction_trigger" {
		t.Fatalf("input = %#v, want trailing compaction_trigger", input)
	}
}

func TestNativeCompactionReusesTurnTransport(t *testing.T) {
	for _, oauth := range []bool{false, true} {
		for _, fallback := range []bool{false, true} {
			t.Run(fmt.Sprintf("oauth=%v/http=%v", oauth, fallback), func(t *testing.T) {
				var upgrades atomic.Int32
				requests := make(chan map[string]any, 3)
				respond := func(body map[string]any) []byte {
					requests <- body
					input, _ := body["input"].([]any)
					for _, raw := range input {
						if item, ok := raw.(map[string]any); ok && item["type"] == "compaction_trigger" {
							return []byte("{\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"opaque-unchanged\"}}\n" + `{"type":"response.completed","response":{"id":"compacted","status":"completed"}}`)
						}
					}
					return []byte(`{"type":"response.completed","response":{"id":"normal","status":"completed","output":[]}}`)
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Upgrade") == "websocket" {
						upgrades.Add(1)
						if fallback {
							http.Error(w, "no websocket", http.StatusUpgradeRequired)
							return
						}
						conn, err := websocket.Accept(w, r, nil)
						if err != nil {
							t.Error(err)
							return
						}
						defer conn.CloseNow()
						for i := 0; i < 3; i++ {
							_, data, err := conn.Read(r.Context())
							if err != nil {
								t.Error(err)
								return
							}
							var body map[string]any
							if err := json.Unmarshal(data, &body); err != nil {
								t.Error(err)
								return
							}
							for _, event := range strings.Split(string(respond(body)), "\n") {
								if err := conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
									t.Error(err)
									return
								}
							}
						}
						return
					}
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					for _, event := range strings.Split(string(respond(body)), "\n") {
						fmt.Fprintf(w, "data: %s\n\n", event)
					}
				}))
				defer srv.Close()
				oldAPI, oldOAuth := OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL
				OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL = srv.URL+"/", srv.URL
				defer func() { OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL = oldAPI, oldOAuth }()
				client := NewWithAPIKey("sk-test")
				if oauth {
					client = NewWithOAuthToken(testOAuthJWT("org_test"), "refresh", time.Now().Add(2*time.Hour).UnixMilli(), "org_test")
				}
				defer client.CloseResponsesTransport()
				ctx, cancel := context.WithTimeout(retrytest.Context(), 5*time.Second)
				defer cancel()
				opts := &AgenticOptions{Model: "gpt-5.6-sol", DisableTools: true, MaxTurns: 1}
				if _, err := client.SendAgentic(ctx, "hello", opts); err != nil {
					t.Fatal(err)
				}
				items := []any{map[string]any{"type": "message", "role": "user", "content": "hello"}}
				compacted, _, err := client.compactAgenticInputItems(ctx, items, nil, opts, oauth)
				if err != nil {
					t.Fatal(err)
				}
				opts.InitialInputItems = compacted
				if _, err := client.SendAgentic(ctx, "continue", opts); err != nil {
					t.Fatal(err)
				}
				if upgrades.Load() != 1 {
					t.Fatalf("upgrades = %d, want one shared connection/one fallback attempt", upgrades.Load())
				}
				<-requests
				<-requests
				last := <-requests
				encoded, _ := json.Marshal(last["input"])
				if !strings.Contains(string(encoded), "opaque-unchanged") {
					t.Fatalf("continuation lost compaction: %s", encoded)
				}
			})
		}
	}
}

func TestBuildAgenticRemoteCompactionV2History_RetainsAssistantAndTruncatesBoundary(t *testing.T) {
	oversized := "prefix-" + strings.Repeat("A", (openAIRemoteCompactionV2RetainedMessageTokenBudget+100)*4) + "-suffix"
	inputItems := []any{
		map[string]any{"type": "message", "role": "user", "content": oversized},
		map[string]any{"type": "message", "role": "assistant", "content": "intermediate result"},
		map[string]any{"type": "message", "role": "assistant", "content": "Message Type: FINAL_ANSWER\nfinished"},
		map[string]any{"type": "function_call", "name": "read_file", "arguments": "{}"},
	}
	compaction := map[string]any{"type": "compaction", "encrypted_content": "summary"}

	history := buildAgenticRemoteCompactionV2History(inputItems, compaction)
	if len(history) != 3 {
		t.Fatalf("history len = %d, want truncated user, assistant, compaction", len(history))
	}
	first := history[0].(map[string]any)
	if first["role"] != "user" {
		t.Fatalf("first retained item = %#v, want user message", first)
	}
	if got := len([]rune(first["content"].(string))); got >= len([]rune(oversized)) {
		t.Fatalf("user message was not truncated; len=%d original=%d", got, len([]rune(oversized)))
	}
	truncated := first["content"].(string)
	if !strings.HasPrefix(truncated, "prefix-") || !strings.HasSuffix(truncated, "-suffix") {
		t.Fatalf("truncated message should preserve prefix and suffix, got %.80q", truncated)
	}
	if !strings.Contains(truncated, "tokens truncated") {
		t.Fatalf("truncated message missing token marker: %.80q", truncated)
	}
	second := history[1].(map[string]any)
	if second["role"] != "assistant" || second["content"] != "intermediate result" {
		t.Fatalf("second retained item = %#v, want intermediate assistant message", second)
	}
	last := history[2].(map[string]any)
	if last["type"] != "compaction" {
		t.Fatalf("last item = %#v, want compaction", last)
	}
}

func TestEstimateInputItemsTokens_UsesModelVisibleBytes(t *testing.T) {
	item := map[string]any{"type": "message", "role": "user", "content": "hello"}
	serialized, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	want := approxOpenAITokensFromByteCount(len(serialized))
	if got := estimateInputItemsTokens([]any{item}); got != want {
		t.Fatalf("estimateInputItemsTokens = %d, want serialized byte estimate %d", got, want)
	}
}

func TestEstimateAgenticResponseItemModelVisibleBytes_EncryptedCompaction(t *testing.T) {
	encryptedContent := strings.Repeat("x", 4000)
	item := map[string]any{"type": "compaction", "encrypted_content": encryptedContent}

	wantBytes := estimateOpenAIReasoningLength(len(encryptedContent))
	wantTokens := approxOpenAITokensFromByteCount(wantBytes)
	if got := estimateInputItemsTokens([]any{item}); got != wantTokens {
		t.Fatalf("estimateInputItemsTokens = %d, want encrypted compaction estimate %d", got, wantTokens)
	}
}

func TestEstimateAgenticResponseItemModelVisibleBytes_ReplacesInlineImagePayload(t *testing.T) {
	payload := strings.Repeat("a", 12000)
	imageURL := "data:image/png;base64," + payload
	item := map[string]any{
		"type": "message",
		"role": "user",
		"content": []any{
			map[string]any{"type": "input_text", "text": "inspect"},
			map[string]any{"type": "input_image", "image_url": imageURL, "detail": "high"},
		},
	}
	serialized, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}

	wantBytes := len(serialized) - len(payload) + openAIResizedImageBytesEstimate
	if got := estimateAgenticResponseItemModelVisibleBytes(item); got != wantBytes {
		t.Fatalf("visible bytes = %d, want image payload replacement %d", got, wantBytes)
	}
}

func TestEstimateAgenticResponseItemModelVisibleBytes_ReplacesInlineAudioPayload(t *testing.T) {
	payload := strings.Repeat("b", 12000)
	audioURL := "data:audio/wav;base64," + payload
	item := map[string]any{
		"type": "message",
		"role": "user",
		"content": []any{
			map[string]any{"type": "input_audio", "audio_url": audioURL},
		},
	}
	serialized, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}

	wantBytes := len(serialized) - len(payload) + approxOpenAIBytesForTokens(approxOpenAITokenCount(audioURL))
	if got := estimateAgenticResponseItemModelVisibleBytes(item); got != wantBytes {
		t.Fatalf("visible bytes = %d, want audio payload replacement %d", got, wantBytes)
	}
}

func TestEstimateAgenticResponseItemModelVisibleBytes_ReplacesEncryptedOutputPayload(t *testing.T) {
	encryptedContent := strings.Repeat("z", 4096)
	item := map[string]any{
		"type": "function_call_output",
		"output": []any{
			map[string]any{"type": "encrypted_content", "encrypted_content": encryptedContent},
		},
	}
	serialized, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}

	wantBytes := len(serialized) - len(encryptedContent) + estimateOpenAIEncryptedFunctionOutputLength(len(encryptedContent))
	if got := estimateAgenticResponseItemModelVisibleBytes(item); got != wantBytes {
		t.Fatalf("visible bytes = %d, want encrypted output replacement %d", got, wantBytes)
	}
}

func TestParseAgenticStream_WithToolUse(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_text.delta","delta":"Let me read that file."}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"file_"}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"path\": \"main.go\"}"}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"file_path\": \"main.go\"}"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":20,"output_tokens":15}}}`,
	})

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.toolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(result.toolCalls))
	}
	tc := result.toolCalls[0]
	if tc.Name != "read_file" {
		t.Errorf("tool name = %q, want read_file", tc.Name)
	}
	if tc.CallID != "call_1" {
		t.Errorf("call_id = %q, want call_1", tc.CallID)
	}

	var args struct {
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		t.Fatalf("parse tool args: %v", err)
	}
	if args.FilePath != "main.go" {
		t.Errorf("file_path = %q, want main.go", args.FilePath)
	}
}

func TestParseAgenticStream_StreamsTextAtFunctionCallBoundary(t *testing.T) {
	pr, pw := io.Pipe()
	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	textCh := make(chan string, 1)
	errCh := make(chan error, 1)

	go func() {
		_, err := client.parseAgenticStreamWithToolCallbacks(pr, func(text string) {
			select {
			case textCh <- text:
			default:
			}
		}, nil, nil, nil)
		errCh <- err
	}()

	_, _ = pw.Write([]byte(buildSSE([]string{
		`{"type":"response.output_text.delta","delta":"I'll inspect that now."}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`,
	})))

	select {
	case got := <-textCh:
		if got != "I'll inspect that now." {
			t.Fatalf("unexpected text callback: %q", got)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("text did not stream at function-call boundary")
	}

	_, _ = pw.Write([]byte(buildSSE([]string{
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"file_path\":\"main.go\"}"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":10,"output_tokens":5}}}`,
	})))
	_ = pw.Close()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("parseAgenticStreamWithToolCallbacks: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("parser did not finish")
	}
}

func TestParseAgenticStream_FunctionCallMissingDoneArgumentsUsesDeltas(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"file_"}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"path\": \"main.go\"}"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":10,"output_tokens":5}}}`,
	})

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.toolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(result.toolCalls))
	}
	if result.toolCalls[0].Arguments != `{"file_path": "main.go"}` {
		t.Fatalf("tool call arguments = %q, want streamed delta args", result.toolCalls[0].Arguments)
	}
	if len(result.outputItems) != 1 {
		t.Fatalf("expected 1 output item, got %d", len(result.outputItems))
	}
	item, ok := result.outputItems[0].(map[string]any)
	if !ok {
		t.Fatalf("output item type = %T, want map[string]any", result.outputItems[0])
	}
	if got := item["arguments"]; got != `{"file_path": "main.go"}` {
		t.Fatalf("output item arguments = %#v, want streamed delta args", got)
	}
}

func TestParseAgenticStream_FunctionCallMissingArgumentsDefaultsToEmptyObject(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":10,"output_tokens":5}}}`,
	})

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.toolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(result.toolCalls))
	}
	if result.toolCalls[0].Arguments != "{}" {
		t.Fatalf("tool call arguments = %q, want {}", result.toolCalls[0].Arguments)
	}
	if len(result.outputItems) != 1 {
		t.Fatalf("expected 1 output item, got %d", len(result.outputItems))
	}
	item, ok := result.outputItems[0].(map[string]any)
	if !ok {
		t.Fatalf("output item type = %T, want map[string]any", result.outputItems[0])
	}
	if got := item["arguments"]; got != "{}" {
		t.Fatalf("output item arguments = %#v, want {}", got)
	}
}

func TestParseAgenticStream_MultipleToolCalls(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"file_path\": \"a.go\"}"}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"call_2","name":"read_file"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_2","name":"read_file","arguments":"{\"file_path\": \"b.go\"}"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":30,"output_tokens":10}}}`,
	})

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.toolCalls) != 2 {
		t.Fatalf("expected 2 tool calls, got %d", len(result.toolCalls))
	}
	if result.toolCalls[0].CallID != "call_1" || result.toolCalls[1].CallID != "call_2" {
		t.Error("tool call IDs mismatch")
	}
}

func TestParseAgenticStream_EmptyStream(t *testing.T) {
	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	_, err := client.parseAgenticStream(strings.NewReader(""), nil, nil)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v, want unexpected EOF", err)
	}
}

func TestParseAgenticStream_StreamError(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_text.delta","delta":"Hello"}`,
		`{"type":"response.error","message":"context_length_exceeded"}`,
	})

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	_, err := client.parseAgenticStream(strings.NewReader(stream), nil, nil)
	if err == nil {
		t.Fatal("expected error from stream error event")
	}
	if !strings.Contains(err.Error(), "context_length_exceeded") {
		t.Errorf("error = %q, want to contain context_length_exceeded", err.Error())
	}
}

func TestParseAgenticStream_WithReasoningDeltas(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.reasoning_summary_text.delta","summary_index":0,"delta":"Plan: inspect handlers."}`,
		`{"type":"response.reasoning_summary_part.added","summary_index":1}`,
		`{"type":"response.reasoning_text.delta","content_index":0,"delta":"I should check task_detail handlers first."}`,
		`{"type":"response.output_text.delta","delta":"Done."}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":10,"output_tokens":4}}}`,
	})

	var (
		textBuf     strings.Builder
		thinkingBuf strings.Builder
	)
	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), func(text string) {
		textBuf.WriteString(text)
	}, func(text string) {
		thinkingBuf.WriteString(text)
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := textBuf.String(); got != "Done." {
		t.Fatalf("text callback = %q, want %q", got, "Done.")
	}
	if got := result.text; got != "Done." {
		t.Fatalf("result.text = %q, want %q", got, "Done.")
	}
	if got := thinkingBuf.String(); got != "Plan: inspect handlers.\n\nI should check task_detail handlers first." {
		t.Fatalf("thinking callback = %q", got)
	}
}

func TestParseAgenticStream_CompletedOnlyTextStillCallsTextCallback(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Recovered final text."}]}],"usage":{"input_tokens":8,"output_tokens":3}}}`,
	})

	var collected strings.Builder
	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), func(text string) {
		collected.WriteString(text)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	if got := collected.String(); got != "Recovered final text." {
		t.Fatalf("text callback = %q, want %q", got, "Recovered final text.")
	}
	if got := result.text; got != "Recovered final text." {
		t.Fatalf("result.text = %q, want %q", got, "Recovered final text.")
	}
}

func TestParseAgenticStream_ReasoningFromOutputItemDone(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_item.done","item":{"type":"reasoning","summary":[{"type":"summary_text","text":"Plan first."}],"content":[{"type":"reasoning_text","text":"Then inspect files."}]}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":9,"output_tokens":4}}}`,
	})

	var thinking strings.Builder
	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	_, err := client.parseAgenticStream(strings.NewReader(stream), nil, func(text string) {
		thinking.WriteString(text)
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := thinking.String(); got != "Plan first.\n\nThen inspect files." {
		t.Fatalf("thinking callback = %q", got)
	}
}

func TestParseAgenticStream_ReasoningFallbackFromCompletedOutput(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"Summarized reasoning."}],"content":[{"type":"reasoning_text","text":"Detailed fallback reasoning."}]}],"usage":{"input_tokens":7,"output_tokens":2}}}`,
	})

	var thinking strings.Builder
	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	_, err := client.parseAgenticStream(strings.NewReader(stream), nil, func(text string) {
		thinking.WriteString(text)
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := thinking.String(); got != "Summarized reasoning.\n\nDetailed fallback reasoning." {
		t.Fatalf("thinking callback = %q", got)
	}
}

func TestParseAgenticStream_UsesSSEEventTypeWhenDataTypeMissing(t *testing.T) {
	stream := strings.Join([]string{
		"event: response.reasoning_summary_text.delta",
		`data: {"summary_index":0,"delta":"Plan via event header."}`,
		"",
		"event: response.output_text.delta",
		`data: {"delta":"Done via event header."}`,
		"",
		"event: response.completed",
		`data: {"response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":11,"output_tokens":6}}}`,
		"",
	}, "\n")

	var (
		textBuf     strings.Builder
		thinkingBuf strings.Builder
	)
	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), func(text string) {
		textBuf.WriteString(text)
	}, func(text string) {
		thinkingBuf.WriteString(text)
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := textBuf.String(); got != "Done via event header." {
		t.Fatalf("text callback = %q", got)
	}
	if got := thinkingBuf.String(); got != "Plan via event header." {
		t.Fatalf("thinking callback = %q", got)
	}
	if got := result.text; got != "Done via event header." {
		t.Fatalf("result.text = %q", got)
	}
}

func TestSendAgentic_ReasoningSummaryPayload(t *testing.T) {
	var gotReasoning map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if v, ok := reqBody["reasoning"].(map[string]any); ok {
			gotReasoning = v
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	_, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model:            "gpt-5.5",
		DisableTools:     true,
		ReasoningEffort:  "xhigh",
		ReasoningSummary: "auto",
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if gotReasoning == nil {
		t.Fatal("expected reasoning payload")
	}
	if got := strings.TrimSpace(stringFromAny(gotReasoning["effort"])); got != "xhigh" {
		t.Fatalf("reasoning.effort = %q, want %q", got, "xhigh")
	}
	if got := strings.TrimSpace(stringFromAny(gotReasoning["summary"])); got != "auto" {
		t.Fatalf("reasoning.summary = %q, want %q", got, "auto")
	}
}

func TestSendAgentic_APIKeyGPT56UsesResponsesLiteWebSocket(t *testing.T) {
	var request map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			t.Fatalf("path = %q, want /v1/responses", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Fatalf("Authorization = %q", got)
		}
		if got := r.Header.Get("ChatGPT-Account-ID"); got != "" {
			t.Fatalf("ChatGPT-Account-ID = %q, want empty", got)
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept websocket: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		_, data, err := conn.Read(r.Context())
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		if err := json.Unmarshal(data, &request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		completed := `{"type":"response.completed","response":{"status":"completed","model":"gpt-5.6-sol","usage":{"input_tokens":2,"output_tokens":1}}}`
		if err := conn.Write(r.Context(), websocket.MessageText, []byte(completed)); err != nil {
			t.Errorf("write completed event: %v", err)
		}
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := NewWithAPIKey("sk-test")
	_, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model:            "gpt-5.6-sol",
		DisableTools:     true,
		ReasoningEffort:  "max",
		ReasoningSummary: "auto",
		WebSearchEnabled: true,
		MaxTurns:         1,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if request["type"] != "response.create" || request["model"] != "gpt-5.6-sol" {
		t.Fatalf("request type/model = %v/%v", request["type"], request["model"])
	}
	for _, field := range []string{"tools", "max_output_tokens", "truncation"} {
		if _, ok := request[field]; ok {
			t.Errorf("Responses Lite websocket request retained %q", field)
		}
	}
	reasoning, _ := request["reasoning"].(map[string]any)
	if reasoning["effort"] != "max" || reasoning["summary"] != "auto" || reasoning["context"] != "all_turns" {
		t.Fatalf("reasoning = %#v", reasoning)
	}
	input, _ := request["input"].([]any)
	if len(input) == 0 || input[0].(map[string]any)["type"] != "additional_tools" {
		t.Fatalf("Responses Lite websocket request omitted additional_tools: %#v", input)
	}
	additionalTools, _ := input[0].(map[string]any)["tools"].([]any)
	foundWebRun := false
	for _, raw := range additionalTools {
		tool, _ := raw.(map[string]any)
		if tool["type"] == "namespace" && tool["name"] == "web" {
			foundWebRun = true
		}
	}
	if !foundWebRun {
		t.Fatalf("Responses Lite websocket request omitted web.run: %#v", additionalTools)
	}
}

func TestSendAgentic_OAuthResponsesLiteStandaloneWebSearch(t *testing.T) {
	for _, model := range []string{"gpt-5.6-sol", "gpt-6.1-sol"} {
		t.Run(model, func(t *testing.T) {
			testOAuthResponsesLiteStandaloneWebSearch(t, model)
		})
	}
}

func testOAuthResponsesLiteStandaloneWebSearch(t *testing.T, model string) {
	t.Helper()
	var searchRequests atomic.Int32
	var callbackResult WebSearchResult
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/alpha/search":
			searchRequests.Add(1)
			var request map[string]any
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode search request: %v", err)
				return
			}
			commands, _ := request["commands"].(map[string]any)
			queries, _ := commands["search_query"].([]any)
			if len(queries) != 1 || queries[0].(map[string]any)["q"] != "OpenAI news" {
				t.Errorf("search commands = %#v", commands)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":"turn0search0: OpenAI news result","results":[{"title":"OpenAI news","url":"https://example.com/news"}]}`))

		case r.Method == http.MethodGet && r.URL.Path == "/responses":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("accept websocket: %v", err)
				return
			}
			defer conn.Close(websocket.StatusNormalClosure, "")

			_, firstData, err := conn.Read(r.Context())
			if err != nil {
				t.Errorf("read first Responses request: %v", err)
				return
			}
			var first map[string]any
			if err := json.Unmarshal(firstData, &first); err != nil {
				t.Errorf("decode first Responses request: %v", err)
				return
			}
			metadata, _ := first["client_metadata"].(map[string]any)
			if first["model"] != model || metadata[responsesLiteMetadataKey] != "true" {
				t.Errorf("model/Lite metadata = %v/%#v", first["model"], metadata)
			}
			if _, ok := first["tools"]; ok {
				t.Error("Responses Lite request unexpectedly contains top-level tools")
			}
			input, _ := first["input"].([]any)
			additional, _ := input[0].(map[string]any)
			liteTools, _ := additional["tools"].([]any)
			foundWebRun := false
			for _, raw := range liteTools {
				tool, _ := raw.(map[string]any)
				if tool["type"] == "namespace" && tool["name"] == "web" {
					foundWebRun = true
				}
				if tool["type"] == "web_search" {
					t.Errorf("hosted web_search leaked into Responses Lite tools: %#v", tool)
				}
			}
			if !foundWebRun {
				t.Fatalf("Responses Lite tools omitted web.run namespace: %#v", liteTools)
			}
			for _, event := range []string{
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"web-1","namespace":"web","name":"run","arguments":"{\"search_query\":[{\"q\":\"OpenAI news\"}]}"}}`,
				fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-1","status":"completed","model":%q}}`, model),
			} {
				if err := conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
					t.Errorf("write first response event: %v", err)
					return
				}
			}

			_, secondData, err := conn.Read(r.Context())
			if err != nil {
				t.Errorf("read second Responses request: %v", err)
				return
			}
			var second map[string]any
			if err := json.Unmarshal(secondData, &second); err != nil {
				t.Errorf("decode second Responses request: %v", err)
				return
			}
			secondInput, _ := second["input"].([]any)
			foundOutput := false
			for _, raw := range secondInput {
				item, _ := raw.(map[string]any)
				if item["type"] == "function_call_output" && item["call_id"] == "web-1" && strings.Contains(stringFromAny(item["output"]), "OpenAI news result") {
					foundOutput = true
				}
			}
			if !foundOutput {
				t.Errorf("second Responses request omitted standalone search output: %#v", secondInput)
			}
			for _, event := range []string{
				`{"type":"response.output_text.delta","delta":"done"}`,
				fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp-2","status":"completed","model":%q}}`, model),
			} {
				if err := conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
					t.Errorf("write second response event: %v", err)
					return
				}
			}

		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	original := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL
	defer func() { OpenAIChatGPTAPIBaseURL = original }()

	client := NewWithOAuthToken(testOAuthJWT("org_test"), "refresh", time.Now().Add(24*time.Hour).UnixMilli(), "org_test")
	resp, err := client.SendAgentic(context.Background(), "Search", &AgenticOptions{
		Model: model, DisableTools: true, WebSearchEnabled: true, MaxTurns: 2,
		OnWebSearchResult: func(result WebSearchResult) { callbackResult = result },
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "done" || searchRequests.Load() != 1 {
		t.Fatalf("response/search requests = %q/%d, want done/1", resp.Text, searchRequests.Load())
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != standaloneWebSearchToolName {
		t.Fatalf("tool calls = %#v, want web.run", resp.ToolCalls)
	}
	if len(resp.WebSearchResults) != 1 || resp.WebSearchResults[0].CallID != "web-1" ||
		!strings.Contains(string(resp.WebSearchResults[0].Results), "https://example.com/news") {
		t.Fatalf("web search results = %#v", resp.WebSearchResults)
	}
	if callbackResult.CallID != "web-1" || !strings.Contains(string(callbackResult.Commands), "OpenAI news") {
		t.Fatalf("callback result = %#v", callbackResult)
	}
}

func TestSendAgentic_ResponsesLiteStreamFailureFallsBackAfterRetries(t *testing.T) {
	var websocketAttempts atomic.Int32
	var httpRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			websocketAttempts.Add(1)
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				t.Errorf("accept websocket: %v", err)
				return
			}
			if _, _, err := conn.Read(r.Context()); err != nil {
				t.Errorf("read websocket request: %v", err)
				return
			}
			_ = conn.Close(websocket.StatusInternalError, "upstream reset")
			return
		}
		httpRequests.Add(1)
		if got := r.Header.Get("x-openai-internal-codex-responses-lite"); got != "true" {
			t.Fatalf("Responses Lite header = %q", got)
		}
		_, _ = w.Write([]byte(buildSSE([]string{
			`{"type":"response.output_text.delta","delta":"recovered"}`,
			`{"type":"response.completed","response":{"status":"completed","model":"gpt-5.6-sol"}}`,
		})))
	}))
	defer srv.Close()

	original := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL
	defer func() { OpenAIChatGPTAPIBaseURL = original }()

	client := NewWithOAuthToken(testOAuthJWT("org_test"), "refresh", time.Now().Add(24*time.Hour).UnixMilli(), "org_test")
	resp, err := client.SendAgentic(retrytest.Context(), "test", &AgenticOptions{
		Model:        "gpt-5.6-sol",
		DisableTools: true,
		MaxTurns:     1,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "recovered" {
		t.Fatalf("Text = %q, want recovered", resp.Text)
	}
	if websocketAttempts.Load() != int32(httpretry.StreamTurnMaxRetries) || httpRequests.Load() != 1 {
		t.Fatalf("attempts websocket=%d HTTP=%d", websocketAttempts.Load(), httpRequests.Load())
	}
}

func TestSendAgentic_ResponsesLiteReusesConnectionAndSendsIncrementalTurn(t *testing.T) {
	var handshakes atomic.Int32
	requests := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handshakes.Add(1)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept websocket: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for turn := 0; turn < 2; turn++ {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				t.Errorf("read turn %d: %v", turn+1, err)
				return
			}
			var request map[string]any
			if err := json.Unmarshal(data, &request); err != nil {
				t.Errorf("decode turn %d: %v", turn+1, err)
				return
			}
			requests <- request
			if turn == 0 {
				events := []string{
					`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"echo","arguments":"{\"value\":\"hello\"}"}}`,
					`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.6-sol"}}`,
				}
				for _, event := range events {
					if err := conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
						t.Errorf("write first-turn event: %v", err)
						return
					}
				}
				continue
			}
			events := []string{
				`{"type":"response.output_text.delta","delta":"done"}`,
				`{"type":"response.completed","response":{"id":"resp_2","status":"completed","model":"gpt-5.6-sol"}}`,
			}
			for _, event := range events {
				if err := conn.Write(r.Context(), websocket.MessageText, []byte(event)); err != nil {
					t.Errorf("write second-turn event: %v", err)
					return
				}
			}
		}
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := NewWithAPIKey("sk-test")
	resp, err := client.SendAgentic(context.Background(), "use echo", &AgenticOptions{
		Model:            "gpt-5.6-sol",
		SkipDefaultTools: true,
		ExtraTools:       []ToolDefinition{{Type: "function", Name: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolExecutor: func(_ context.Context, _ string, _ json.RawMessage) (string, bool, error) {
			return "hello", false, nil
		},
		MaxTurns: 2,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "done" {
		t.Fatalf("Text = %q, want done", resp.Text)
	}
	if handshakes.Load() != 1 {
		t.Fatalf("websocket handshakes = %d, want 1", handshakes.Load())
	}
	first := <-requests
	second := <-requests
	if _, ok := first["previous_response_id"]; ok {
		t.Fatalf("first request unexpectedly has previous_response_id")
	}
	if second["previous_response_id"] != "resp_1" {
		t.Fatalf("second previous_response_id = %#v", second["previous_response_id"])
	}
	input, _ := second["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("incremental input = %#v, want one tool result", input)
	}
	item, _ := input[0].(map[string]any)
	if item["type"] != "function_call_output" || item["call_id"] != "call_1" {
		t.Fatalf("incremental item = %#v", item)
	}
}

func TestSendAgentic_OAuthModelsReplayEncryptedReasoningWithStoreFalse(t *testing.T) {
	models := []string{"gpt-5.5", "gpt-5.5-pro", "gpt-5.3-codex"}
	requests := make(chan map[string]any, len(models)*2)
	var turns atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		requests <- request
		w.Header().Set("Content-Type", "text/event-stream")
		model := stringFromAny(request["model"])
		if turns.Add(1)%2 == 1 {
			_, _ = w.Write([]byte(buildSSE([]string{
				`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","encrypted_content":"opaque-state","summary":[]}}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"call_1","name":"echo","arguments":"{}"}}`,
				fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","model":%q}}`, model),
			})))
			return
		}
		_, _ = w.Write([]byte(buildSSE([]string{
			`{"type":"response.output_text.delta","delta":"done"}`,
			fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","model":%q}}`, model),
		})))
	}))
	defer srv.Close()

	original := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL
	defer func() { OpenAIChatGPTAPIBaseURL = original }()

	for _, model := range models {
		t.Run(model, func(t *testing.T) {
			client := newHTTPTestOAuthClient(testOAuthJWT("org_test"), "refresh", time.Now().Add(2*time.Hour).UnixMilli(), "org_test")
			resp, err := client.SendAgentic(context.Background(), "use echo", &AgenticOptions{
				Model:            model,
				SkipDefaultTools: true,
				ExtraTools:       []ToolDefinition{{Type: "function", Name: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}},
				ToolExecutor: func(_ context.Context, _ string, _ json.RawMessage) (string, bool, error) {
					return "echoed", false, nil
				},
				MaxTurns: 2,
			})
			if err != nil {
				t.Fatalf("SendAgentic: %v", err)
			}
			if resp.Text != "done" {
				t.Fatalf("Text = %q, want done", resp.Text)
			}

			first := <-requests
			second := <-requests
			for turn, request := range []map[string]any{first, second} {
				if request["model"] != model {
					t.Fatalf("turn %d model = %#v, want %q", turn+1, request["model"], model)
				}
				if stored, ok := request["store"].(bool); !ok || stored {
					t.Fatalf("turn %d store = %#v, want false", turn+1, request["store"])
				}
				include, _ := request["include"].([]any)
				if len(include) != 1 || include[0] != "reasoning.encrypted_content" {
					t.Fatalf("turn %d include = %#v", turn+1, request["include"])
				}
			}
			input, _ := second["input"].([]any)
			var replayedReasoning map[string]any
			for _, raw := range input {
				item, _ := raw.(map[string]any)
				if item["type"] == "reasoning" {
					replayedReasoning = item
				}
			}
			if replayedReasoning == nil || replayedReasoning["encrypted_content"] != "opaque-state" {
				t.Fatalf("second-turn reasoning = %#v", replayedReasoning)
			}
		})
	}
}

func TestSendAgentic_TextOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello from agentic\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hello from agentic\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "Hello", &AgenticOptions{
		Model:        "gpt-5.3-codex",
		DisableTools: true,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "Hello from agentic" {
		t.Errorf("Text = %q, want %q", resp.Text, "Hello from agentic")
	}
	if len(resp.ToolCalls) != 0 {
		t.Errorf("expected 0 tool calls, got %d", len(resp.ToolCalls))
	}
}

func TestSendAgentic_InjectsToolBoundarySteeringAfterFunctionOutput(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var turnCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn := int(atomic.AddInt32(&turnCount, 1))
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		if err := json.Unmarshal(body, &reqBody); err != nil {
			t.Fatalf("unmarshal request: %v", err)
		}
		if turn == 2 {
			input, ok := reqBody["input"].([]any)
			if !ok || len(input) < 2 {
				t.Fatalf("turn 2 input = %#v, want function output plus steering message", reqBody["input"])
			}
			var foundOutput bool
			for _, item := range input {
				m, _ := item.(map[string]any)
				if m["type"] == "function_call_output" && m["call_id"] == "call_1" {
					foundOutput = true
					if output, _ := m["output"].(string); !strings.Contains(output, "hello world") {
						t.Fatalf("tool output = %q, want file content", output)
					}
				}
			}
			if !foundOutput {
				t.Fatalf("turn 2 missing function_call_output in %#v", input)
			}
			last, _ := input[len(input)-1].(map[string]any)
			if last["type"] != "message" || last["role"] != "user" || last["content"] != "actually only review it" {
				t.Fatalf("turn 2 last input item = %#v, want steering user message", last)
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		if turn == 1 {
			argsJSON, _ := json.Marshal(map[string]string{"file_path": testFile})
			argsStr, _ := json.Marshal(string(argsJSON))
			_, _ = w.Write([]byte(
				`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}` + "\n\n" +
					fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":%s}}`, argsStr) + "\n\n" +
					`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":20,"output_tokens":15}}}` + "\n\n",
			))
			return
		}
		_, _ = w.Write([]byte(
			`data: {"type":"response.output_text.delta","delta":"Reviewed only."}` + "\n\n" +
				`data: {"type":"response.completed","response":{"id":"resp_2","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":30,"output_tokens":10}}}` + "\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	var callbackCalls int
	resp, err := client.SendAgentic(context.Background(), "fix the bug", &AgenticOptions{
		Model:    "gpt-5.3-codex",
		MaxTurns: 1,
		WorkDir:  tmpDir,
		OnToolBoundarySteering: func(ctx context.Context) (string, error) {
			callbackCalls++
			return "actually only review it", nil
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if callbackCalls != 1 {
		t.Fatalf("callbackCalls = %d, want 1", callbackCalls)
	}
	if resp.Text != "Reviewed only." {
		t.Fatalf("resp.Text = %q, want Reviewed only.", resp.Text)
	}
	if got := atomic.LoadInt32(&turnCount); got != 2 {
		t.Fatalf("turnCount = %d, want 2", got)
	}
}

func TestSendAgentic_ToolCalling(t *testing.T) {
	// Create a temp file for the tool to read
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}

	turnCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turnCount++

		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		json.Unmarshal(body, &reqBody)

		// Verify tools are present in request
		if turnCount == 1 {
			tools, ok := reqBody["tools"].([]any)
			if !ok || len(tools) == 0 {
				t.Error("expected tools in first request")
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")

		if turnCount == 1 {
			// Turn 1: Return a function_call for read_file
			// Build the arguments JSON, then marshal it as a string for embedding
			argsJSON, _ := json.Marshal(map[string]string{"file_path": testFile})
			argsStr, _ := json.Marshal(string(argsJSON)) // double-encode for embedding in JSON

			addedEvt := fmt.Sprintf(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`)
			doneEvt := fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":%s}}`, argsStr)
			completedEvt := `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":20,"output_tokens":15}}}`

			_, _ = w.Write([]byte(addedEvt + "\n\n" + doneEvt + "\n\n" + completedEvt + "\n\n"))
		} else {
			// Turn 2: Verify tool result is in input and return final text
			input, ok := reqBody["input"].([]any)
			if ok {
				// Should contain function_call_output
				found := false
				for _, item := range input {
					if m, ok := item.(map[string]any); ok {
						if m["type"] == "function_call_output" && m["call_id"] == "call_1" {
							found = true
							output := m["output"].(string)
							if !strings.HasPrefix(output, "1\thello world\n") || strings.Contains(output, "     1\t") {
								t.Errorf("model-facing read_file output must use compact line prefix, got: %q", output)
							}
						}
					}
				}
				if !found {
					t.Error("expected function_call_output in turn 2 input")
				}
			}

			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"File contents read successfully.\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":30,\"output_tokens\":10}}}\n\n",
			))
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	var toolUseCalled, toolResultCalled bool
	resp, err := client.SendAgentic(context.Background(), "Read test.txt", &AgenticOptions{
		Model:   "gpt-5.3-codex",
		WorkDir: tmpDir,
		OnToolUse: func(name string, input json.RawMessage) {
			toolUseCalled = true
			if name != "read_file" {
				t.Errorf("OnToolUse name = %q, want read_file", name)
			}
		},
		OnToolResult: func(name string, output string, isError bool) {
			toolResultCalled = true
			if isError {
				t.Error("tool result should not be an error")
			}
			if !strings.Contains(output, "hello world") {
				t.Errorf("tool output should contain 'hello world', got: %s", output)
			}
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if !toolUseCalled {
		t.Error("OnToolUse callback not called")
	}
	if !toolResultCalled {
		t.Error("OnToolResult callback not called")
	}
	if turnCount != 2 {
		t.Errorf("expected 2 turns, got %d", turnCount)
	}
	if len(resp.ToolCalls) != 1 {
		t.Errorf("expected 1 tool call, got %d", len(resp.ToolCalls))
	}
	if resp.ToolCalls[0].Name != "read_file" {
		t.Errorf("tool call name = %q, want read_file", resp.ToolCalls[0].Name)
	}
	if resp.Text != "File contents read successfully." {
		t.Errorf("Text = %q, want %q", resp.Text, "File contents read successfully.")
	}
	if resp.InputTokens != 50 {
		t.Errorf("InputTokens = %d, want 50 (20+30)", resp.InputTokens)
	}
}

func TestSendAgentic_ReadOnlyToolCallsExecuteInParallel(t *testing.T) {
	turnCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turnCount++
		w.Header().Set("Content-Type", "text/event-stream")
		if turnCount == 1 {
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read_file\"}}\n\n" +
					"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read_file\",\"arguments\":\"{\\\"file_path\\\":\\\"test.txt\\\"}\"}}\n\n" +
					"data: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_2\",\"name\":\"grep_search\"}}\n\n" +
					"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"call_2\",\"name\":\"grep_search\",\"arguments\":\"{\\\"pattern\\\":\\\"test\\\"}\"}}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":12,\"output_tokens\":8}}}\n\n",
			))
			return
		}
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	var inFlight int32
	var maxInFlight int32

	client := newHTTPTestAPIKeyClient("sk-test")
	_, err := client.SendAgentic(context.Background(), "parallel tools", &AgenticOptions{
		Model: "gpt-5.3-codex",
		ToolExecutor: func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
			curr := atomic.AddInt32(&inFlight, 1)
			for {
				prev := atomic.LoadInt32(&maxInFlight)
				if curr <= prev || atomic.CompareAndSwapInt32(&maxInFlight, prev, curr) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			return "ok", false, nil
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if maxInFlight < 2 {
		t.Fatalf("expected parallel execution for read-only tools, max in-flight=%d", maxInFlight)
	}
}

func TestSendAgentic_MutatingToolMixStaysSerial(t *testing.T) {
	turnCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turnCount++
		w.Header().Set("Content-Type", "text/event-stream")
		if turnCount == 1 {
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read_file\"}}\n\n" +
					"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"read_file\",\"arguments\":\"{\\\"file_path\\\":\\\"test.txt\\\"}\"}}\n\n" +
					"data: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_2\",\"name\":\"bash\"}}\n\n" +
					"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"call_2\",\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"true\\\"}\"}}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":12,\"output_tokens\":8}}}\n\n",
			))
			return
		}
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	var inFlight int32
	var maxInFlight int32

	client := newHTTPTestAPIKeyClient("sk-test")
	_, err := client.SendAgentic(context.Background(), "serial tools", &AgenticOptions{
		Model: "gpt-5.3-codex",
		ToolExecutor: func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
			curr := atomic.AddInt32(&inFlight, 1)
			for {
				prev := atomic.LoadInt32(&maxInFlight)
				if curr <= prev || atomic.CompareAndSwapInt32(&maxInFlight, prev, curr) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			atomic.AddInt32(&inFlight, -1)
			return "ok", false, nil
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if maxInFlight != 1 {
		t.Fatalf("expected serial execution when mutating tool is present, max in-flight=%d", maxInFlight)
	}
}

func TestSendAgentic_MaxTurns(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// Always return a tool call to test max turns limit
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"bash\"}}\n\n" +
				"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"bash\",\"arguments\":\"{\\\"command\\\": \\\"echo hi\\\"}\"}}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "echo", &AgenticOptions{
		Model:    "gpt-5.3-codex",
		MaxTurns: 3,
		WorkDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	// Should have 3 tool calls (one per turn)
	if len(resp.ToolCalls) != 3 {
		t.Errorf("expected 3 tool calls (max turns=3), got %d", len(resp.ToolCalls))
	}
}

func TestSendAgentic_DefaultMaxTurnsNoLimit(t *testing.T) {
	const toolTurns = 30
	turnCount := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turnCount++
		w.Header().Set("Content-Type", "text/event-stream")

		if turnCount <= toolTurns {
			callID := fmt.Sprintf("call_%d", turnCount)
			_, _ = w.Write([]byte(fmt.Sprintf(
				"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"%s\",\"name\":\"bash\"}}\n\n"+
					"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"%s\",\"name\":\"bash\",\"arguments\":\"{\\\"command\\\": \\\"echo hi\\\"}\"}}\n\n"+
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_%d\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n",
				callID, callID, turnCount,
			)))
			return
		}

		_, _ = w.Write([]byte(fmt.Sprintf(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"completed after many turns\"}\n\n"+
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_%d\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n",
			turnCount,
		)))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "echo", &AgenticOptions{
		Model:   "gpt-5.3-codex",
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if turnCount != toolTurns+1 {
		t.Fatalf("expected %d total turns, got %d", toolTurns+1, turnCount)
	}
	if len(resp.ToolCalls) != toolTurns {
		t.Fatalf("expected %d tool calls, got %d", toolTurns, len(resp.ToolCalls))
	}
	if resp.Text != "completed after many turns" {
		t.Fatalf("expected final text after >25 turns, got %q", resp.Text)
	}
}

func TestSendAgentic_DisableTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		json.Unmarshal(body, &reqBody)

		// Verify no tools in request
		if _, ok := reqBody["tools"]; ok {
			t.Error("expected no tools when DisableTools=true")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"No tools available.\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":3}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model:        "gpt-5.3-codex",
		DisableTools: true,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "No tools available." {
		t.Errorf("Text = %q", resp.Text)
	}
}

func TestSendAgentic_WithRetry(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"temporarily unavailable"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(retrytest.Context(), "test", &AgenticOptions{
		Model:        "gpt-5.3-codex",
		DisableTools: true,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "ok" {
		t.Errorf("Text = %q, want ok", resp.Text)
	}
	if attempts != 3 {
		t.Errorf("expected 3 attempts, got %d", attempts)
	}
}

func TestSendAgentic_DoesNotRetryRateLimit(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	_, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model:        "gpt-5.3-codex",
		DisableTools: true,
	})
	if err == nil {
		t.Fatal("expected rate-limit error")
	}
	if attempts != 1 {
		t.Errorf("expected 1 attempt, got %d", attempts)
	}
}

func TestSendAgentic_RetriesStreamAfterPartialOutputFromTurnState(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		w.Header().Set("Content-Type", "text/event-stream")
		if attempts == 1 {
			_, _ = w.Write([]byte(`data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"))
			return
		}
		_, _ = w.Write([]byte(
			`data: {"type":"response.output_text.delta","delta":"done"}` + "\n\n" +
				`data: {"type":"response.completed","response":{"id":"resp_2","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":5,"output_tokens":1}}}` + "\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	var streamed strings.Builder
	resp, err := client.SendAgentic(retrytest.Context(), "test", &AgenticOptions{
		Model:        "gpt-5.3-codex",
		DisableTools: true,
		OnText: func(text string) {
			streamed.WriteString(text)
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	if resp.Text != "done" {
		t.Fatalf("Text = %q, want done", resp.Text)
	}
	// The provider response is rebuilt from retry state, while the live stream
	// intentionally preserves text already emitted by the failed attempt.
	if streamed.String() != "partialdone" {
		t.Fatalf("streamed text = %q, want partialdone", streamed.String())
	}
}

func TestSendAgentic_RetriedTurnReplaysCompletedToolOutput(t *testing.T) {
	var attempts int32
	var toolExecutions int32
	var retrySawToolOutput bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := atomic.AddInt32(&attempts, 1)
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		if err := json.Unmarshal(body, &reqBody); err != nil {
			t.Fatalf("unmarshal request: %v", err)
		}
		if attempt == 3 {
			input, _ := reqBody["input"].([]any)
			for _, item := range input {
				m, _ := item.(map[string]any)
				if m["type"] == "function_call_output" && m["call_id"] == "call_1" && m["output"] == "tool result" {
					retrySawToolOutput = true
				}
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		switch attempt {
		case 1:
			args, _ := json.Marshal(`{"query":"x"}`)
			_, _ = w.Write([]byte(
				`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"lookup"}}` + "\n\n" +
					fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"lookup","arguments":%s}}`, args) + "\n\n" +
					`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":10,"output_tokens":4}}}` + "\n\n",
			))
		case 2:
			_, _ = w.Write([]byte(`data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"))
		default:
			_, _ = w.Write([]byte(
				`data: {"type":"response.output_text.delta","delta":"final"}` + "\n\n" +
					`data: {"type":"response.completed","response":{"id":"resp_3","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":12,"output_tokens":2}}}` + "\n\n",
			))
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(retrytest.Context(), "use lookup", &AgenticOptions{
		Model:            "gpt-5.3-codex",
		SkipDefaultTools: true,
		ExtraTools:       []ToolDefinition{{Type: "function", Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
			atomic.AddInt32(&toolExecutions, 1)
			return "tool result", false, nil
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
	if got := atomic.LoadInt32(&toolExecutions); got != 1 {
		t.Fatalf("tool executions = %d, want 1", got)
	}
	if !retrySawToolOutput {
		t.Fatal("retried turn did not include completed function_call_output")
	}
	if resp.Text != "final" {
		t.Fatalf("Text = %q, want final", resp.Text)
	}
}

func TestSendAgentic_OAuthUsesCorrectEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("originator"); got != "codex_cli_rs" {
			t.Errorf("originator = %q, want codex_cli_rs", got)
		}
		if got := r.URL.Query().Get("client_version"); got != "0.144.0" {
			t.Errorf("client_version = %q, want 0.144.0", got)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if got := body["model"]; got != "gpt-5.5" {
			t.Fatalf("model = %#v, want gpt-5.5", got)
		}
		if got := r.Header.Get("x-openai-internal-codex-responses-lite"); got != "" {
			t.Fatalf("responses-lite header = %q, want omitted for HTTP SSE", got)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldChatGPTBaseURL := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIChatGPTAPIBaseURL = oldChatGPTBaseURL }()

	client := newHTTPTestOAuthClient(testOAuthJWT("org_test"), "refresh", time.Now().Add(2*time.Hour).UnixMilli(), "org_test")
	resp, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model:        "gpt-5.5",
		DisableTools: true,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "ok" {
		t.Errorf("Text = %q, want ok", resp.Text)
	}
}

func TestSendAgentic_AutoCompactionBeforeFirstTurn_APIKey(t *testing.T) {
	requests := 0
	var compactionCallback string
	var progress []llmcontracts.CompactionProgress

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		switch requests {
		case 1:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 1 path = %q, want /responses/compact", r.URL.Path)
			}
			if got := body["instructions"]; got != openAICompactionInstructions {
				t.Fatalf("instructions = %#v, want compaction instructions", got)
			}
			input := body["input"].([]any)
			msg := input[0].(map[string]any)
			content := msg["content"].(string)
			if !strings.Contains(content, "previously compacted history") {
				t.Fatalf("compaction input missing prior history: %s", content)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"previously compacted history"},{"type":"compaction","encrypted_content":"history summary"}]}`))
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			input := body["input"].([]any)
			if len(input) < 3 {
				t.Fatalf("input len = %d, want at least 3 (compacted history + current prompt)", len(input))
			}
			foundCompaction := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "compaction" {
					foundCompaction = true
					break
				}
			}
			if !foundCompaction {
				t.Fatal("expected compacted history to include compaction item")
			}
			currentMsg, ok := input[len(input)-1].(map[string]any)
			if !ok {
				t.Fatalf("last input item type = %T, want map[string]any", input[len(input)-1])
			}
			if got := currentMsg["content"].(string); got != "current task" {
				t.Fatalf("current prompt = %q, want current task", got)
			}
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"final answer\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_final\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":8,\"output_tokens\":3}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	client.History = []Message{
		{Role: "user", Content: "previously compacted history"},
		{Role: "assistant", Content: "assistant response"},
	}

	resp, err := client.SendAgentic(context.Background(), "current task", &AgenticOptions{
		Model:                    "gpt-5.3-codex",
		DisableTools:             true,
		AutoCompaction:           true,
		CompactionTokenThreshold: 1,
		OnCompactionProgress:     func(event llmcontracts.CompactionProgress) { progress = append(progress, event) },
		OnCompaction: func(summary string) {
			compactionCallback = summary
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if len(progress) != 2 || progress[0].State != "started" || progress[1].State != "done" {
		t.Fatalf("compaction progress = %#v", progress)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if len(resp.CompactedInputItems) == 0 {
		t.Fatal("expected provider-native compacted input items to be available for persistence")
	}
	if compactionCallback != "" {
		t.Fatalf("opaque compaction content must not be exposed as summary: %q", compactionCallback)
	}
	if resp.Text != "final answer" {
		t.Fatalf("Text = %q, want final answer", resp.Text)
	}
}

func TestSendAgentic_ForceCompactionBeforeTurnUsesNativeCompaction(t *testing.T) {
	requests := 0
	var compactionCallback string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		switch requests {
		case 1:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 1 path = %q, want forced /responses/compact", r.URL.Path)
			}
			input := body["input"].([]any)
			if len(input) != 2 {
				t.Fatalf("forced compaction input len = %d, want prior history only", len(input))
			}
			for _, raw := range input {
				item := raw.(map[string]any)
				if strings.Contains(fmt.Sprint(item["content"]), "current task with large attachment") {
					t.Fatalf("forced pre-turn compaction must not compact pending prompt: %#v", input)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"short history"},{"type":"compaction","encrypted_content":"forced summary"}]}`))
		case 2:
			if !strings.HasSuffix(r.URL.Path, "/responses") {
				t.Fatalf("request 2 path = %q, want /responses", r.URL.Path)
			}
			input := body["input"].([]any)
			foundCompaction := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if ok && item["type"] == "compaction" {
					foundCompaction = true
				}
			}
			if !foundCompaction {
				t.Fatalf("turn request missing forced compaction item: %#v", input)
			}
			currentMsg := input[len(input)-1].(map[string]any)
			if got := currentMsg["content"].(string); got != "current task with large attachment" {
				t.Fatalf("current prompt = %q, want unmodified pending prompt", got)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_final\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":8,\"output_tokens\":2}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	client.History = []Message{
		{Role: "user", Content: "short history"},
		{Role: "assistant", Content: "short answer"},
	}

	resp, err := client.SendAgentic(context.Background(), "current task with large attachment", &AgenticOptions{
		Model:                     "gpt-5.3-codex",
		DisableTools:              true,
		AutoCompaction:            true,
		CompactionTokenThreshold:  10000,
		ForceCompactionBeforeTurn: true,
		OnCompaction: func(summary string) {
			compactionCallback = summary
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if !resp.Compacted || compactionCallback != "" {
		t.Fatalf("compaction result compacted=%v callback=%q", resp.Compacted, compactionCallback)
	}
}

func TestSendAgentic_AutoCompactionUsesDedicatedCompactionPrompt(t *testing.T) {
	requests := 0
	systemPrompt := "SYSTEM: use managed memory and selected project skills"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		switch requests {
		case 1:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 1 path = %q, want /responses/compact", r.URL.Path)
			}
			if got := body["instructions"]; got != openAICompactionInstructions {
				t.Fatalf("compaction instructions = %#v, want %#v", got, openAICompactionInstructions)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"older context"},{"type":"compaction","encrypted_content":"summary"}]}`))
		case 2:
			if got := body["instructions"]; got != systemPrompt {
				t.Fatalf("turn instructions = %#v, want %#v", got, systemPrompt)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_final\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":8,\"output_tokens\":3}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	client.History = []Message{
		{Role: "user", Content: "older context"},
		{Role: "assistant", Content: "assistant response"},
	}

	resp, err := client.SendAgentic(context.Background(), "current task", &AgenticOptions{
		Model:                    "gpt-5.3-codex",
		System:                   systemPrompt,
		DisableTools:             true,
		AutoCompaction:           true,
		CompactionTokenThreshold: 1,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if resp.Text != "ok" {
		t.Fatalf("Text = %q, want ok", resp.Text)
	}
}

func TestSendAgentic_AutoCompactionUsesCompactionPromptOverride(t *testing.T) {
	requests := 0
	customCompactionPrompt := "Summarize recent work only. Return concise notes."

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		switch requests {
		case 1:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 1 path = %q, want /responses/compact", r.URL.Path)
			}
			if got := body["instructions"]; got != customCompactionPrompt {
				t.Fatalf("compaction instructions = %#v, want %#v", got, customCompactionPrompt)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"older context"},{"type":"compaction","encrypted_content":"summary"}]}`))
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_final\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":8,\"output_tokens\":3}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	client.History = []Message{
		{Role: "user", Content: "older context"},
		{Role: "assistant", Content: "assistant response"},
	}

	resp, err := client.SendAgentic(context.Background(), "current task", &AgenticOptions{
		Model:                    "gpt-5.3-codex",
		DisableTools:             true,
		AutoCompaction:           true,
		CompactionTokenThreshold: 1,
		CompactionPrompt:         customCompactionPrompt,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if resp.Text != "ok" {
		t.Fatalf("Text = %q, want ok", resp.Text)
	}
}

func TestSendAgentic_AutoCompactionMidTurn_APIKey(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	if err := os.WriteFile(testFile, []byte("hello world\n"), 0644); err != nil {
		t.Fatal(err)
	}

	requests := 0
	var compactionCallback string
	var steeringClaimed atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		switch requests {
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			if _, ok := body["tools"]; !ok {
				t.Fatal("first request should include tools")
			}
			argsJSON, _ := json.Marshal(map[string]string{"file_path": testFile})
			argsStr, _ := json.Marshal(string(argsJSON))
			addedEvt := fmt.Sprintf(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`)
			doneEvt := fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":%s}}`, argsStr)
			completedEvt := `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":20,"output_tokens":5}}}`
			_, _ = w.Write([]byte(addedEvt + "\n\n" + doneEvt + "\n\n" + completedEvt + "\n\n"))
		case 2:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 2 path = %q, want /responses/compact", r.URL.Path)
			}
			input := body["input"].([]any)
			foundToolCall := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "function_call" {
					foundToolCall = true
					break
				}
			}
			if !foundToolCall {
				t.Fatal("compaction input missing function_call")
			}
			if encoded, _ := json.Marshal(input); strings.Contains(string(encoded), "after compaction") {
				t.Fatalf("pending steering entered tool-continuation compaction: %s", encoded)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"Read test.txt"},{"type":"compaction","encrypted_content":"tool summary"}]}`))
		case 3:
			w.Header().Set("Content-Type", "text/event-stream")
			input := body["input"].([]any)
			encodedContext, _ := json.Marshal(input)
			if !strings.Contains(string(encodedContext), "openvibely_execution_environment") || !strings.Contains(string(encodedContext), "Shell:") || strings.Contains(string(encodedContext), "Shell executable:") {
				t.Fatalf("environment not restored after compaction: %s", encodedContext)
			}
			if len(input) < 2 {
				t.Fatalf("input len = %d, want at least 2 after compaction", len(input))
			}
			foundCompaction := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "compaction" {
					foundCompaction = true
				}
			}
			if !foundCompaction {
				t.Fatal("post-compaction request should include compaction item")
			}
			if encoded, _ := json.Marshal(input); strings.Contains(string(encoded), "after compaction") {
				t.Fatalf("steering was drained before required continuation: %s", encoded)
			}
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_3\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":7,\"output_tokens\":2}}}\n\n",
			))
		case 4:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 4 path = %q, want /responses/compact", r.URL.Path)
			}
			input := body["input"].([]any)
			if encoded, _ := json.Marshal(input); strings.Contains(string(encoded), "after compaction") {
				t.Fatalf("claimed steering entered compaction: %s", encoded)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"Read test.txt"},{"type":"compaction","encrypted_content":"second summary"}]}`))
		case 5:
			w.Header().Set("Content-Type", "text/event-stream")
			input := body["input"].([]any)
			encoded, _ := json.Marshal(input)
			if !strings.Contains(string(encoded), "after compaction") {
				t.Fatalf("post-compaction request missing pending steering: %s", encoded)
			}
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_5\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":7,\"output_tokens\":2}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "Read test.txt", &AgenticOptions{
		Model:                    "gpt-5.3-codex",
		MaxTurns:                 1,
		WorkDir:                  tmpDir,
		AutoCompaction:           true,
		CompactionTokenThreshold: 1,
		OnCompaction: func(summary string) {
			compactionCallback = summary
		},
		OnLocalSteering: func(context.Context) (LocalSteeringInput, error) {
			if steeringClaimed.CompareAndSwap(false, true) {
				return LocalSteeringInput{Text: "after compaction"}, nil
			}
			return LocalSteeringInput{}, nil
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requests != 5 {
		t.Fatalf("requests = %d, want 5", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if compactionCallback != "" {
		t.Fatalf("opaque compaction content must not be exposed as summary: %q", compactionCallback)
	}
	if resp.Text != "done" {
		t.Fatalf("Text = %q, want done", resp.Text)
	}
}

func TestSendAgentic_AutoCompactionOAuthUsesOAuthRequestShape(t *testing.T) {
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		if got := r.Header.Get("originator"); got != "codex_cli_rs" {
			t.Fatalf("originator = %q, want codex_cli_rs", got)
		}
		if got := r.URL.Query().Get("client_version"); got != "0.144.0" {
			t.Fatalf("client_version = %q, want 0.144.0", got)
		}

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if got := body["model"]; got != "gpt-5.5" {
			t.Fatalf("model = %#v, want gpt-5.5", got)
		}
		if got := r.Header.Get("x-openai-internal-codex-responses-lite"); got != "" {
			t.Fatalf("responses-lite header = %q, want omitted for HTTP SSE", got)
		}
		if strings.HasSuffix(r.URL.Path, "/responses/compact") {
			if _, ok := body["store"]; ok {
				t.Fatalf("compaction payload should omit store, got %#v", body["store"])
			}
		} else {
			if got, ok := body["store"].(bool); !ok || got {
				t.Fatalf("store = %#v, want false", body["store"])
			}
		}
		if _, ok := body["max_output_tokens"]; ok {
			t.Fatalf("max_output_tokens should be omitted for OAuth requests")
		}

		if requests == 1 {
			if strings.HasSuffix(r.URL.Path, "/responses/compact") || !strings.HasSuffix(r.URL.Path, "/responses") {
				t.Fatalf("request 1 path = %q, want /responses compaction", r.URL.Path)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"oauth summary\"}}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_compact\",\"status\":\"completed\",\"model\":\"gpt-5.5\",\"usage\":{\"input_tokens\":9,\"output_tokens\":2}}}\n\n",
			))
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		input := body["input"].([]any)
		if len(input) < 2 {
			t.Fatalf("input len = %d, want compaction plus current prompt", len(input))
		}
		foundCompaction := false
		for _, raw := range input {
			item, ok := raw.(map[string]any)
			if ok && item["type"] == "compaction" {
				foundCompaction = true
				break
			}
		}
		if !foundCompaction {
			t.Fatalf("turn input missing compaction item: %#v", input)
		}
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_final\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldChatGPTBaseURL := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIChatGPTAPIBaseURL = oldChatGPTBaseURL }()

	client := newHTTPTestOAuthClient(testOAuthJWT("org_test"), "refresh", time.Now().Add(2*time.Hour).UnixMilli(), "org_test")
	client.History = []Message{{Role: "user", Content: "oauth history"}}

	resp, err := client.SendAgentic(context.Background(), "continue", &AgenticOptions{
		Model:                    "gpt-5.5",
		DisableTools:             true,
		AutoCompaction:           true,
		CompactionTokenThreshold: 1,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if resp.Text != "ok" {
		t.Fatalf("Text = %q, want ok", resp.Text)
	}
}

func TestSendAgentic_AutoCompactionOAuthUsesResponsesEndpoint(t *testing.T) {
	requests := 0
	var compactionCallback string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		if got := r.Header.Get("originator"); got != "codex_cli_rs" {
			t.Fatalf("originator = %q, want codex_cli_rs", got)
		}
		if got := r.URL.Query().Get("client_version"); got != "0.144.0" {
			t.Fatalf("client_version = %q, want 0.144.0", got)
		}

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if got := body["model"]; got != "gpt-5.5" {
			t.Fatalf("model = %#v, want gpt-5.5", got)
		}
		if _, ok := body["max_output_tokens"]; ok {
			t.Fatalf("max_output_tokens should be omitted for OAuth requests")
		}

		switch requests {
		case 1:
			if strings.HasSuffix(r.URL.Path, "/responses/compact") || !strings.HasSuffix(r.URL.Path, "/responses") {
				t.Fatalf("request 1 path = %q, want /responses compaction", r.URL.Path)
			}
			if got := body["instructions"]; got != "You are a helpful assistant." {
				t.Fatalf("compaction instructions = %#v, want base instructions", got)
			}
			if got, ok := body["store"].(bool); !ok || got {
				t.Fatalf("compaction store = %#v, want false", body["store"])
			}
			input := body["input"].([]any)
			trigger, ok := input[len(input)-1].(map[string]any)
			if !ok || trigger["type"] != "compaction_trigger" {
				t.Fatalf("last compaction input = %#v, want compaction_trigger", input[len(input)-1])
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"oauth summary\"}}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_compact\",\"status\":\"completed\",\"model\":\"gpt-5.5\",\"usage\":{\"input_tokens\":9,\"output_tokens\":2}}}\n\n",
			))
		case 2:
			if !strings.HasSuffix(r.URL.Path, "/responses") {
				t.Fatalf("request 2 path = %q, want /responses", r.URL.Path)
			}
			input := body["input"].([]any)
			if len(input) < 2 {
				t.Fatalf("input len = %d, want compaction plus current prompt", len(input))
			}
			foundCompaction := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if ok && item["type"] == "compaction" {
					foundCompaction = true
					break
				}
			}
			if !foundCompaction {
				t.Fatalf("turn input missing compaction item: %#v", input)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_final\",\"status\":\"completed\",\"model\":\"gpt-5.5\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldChatGPTBaseURL := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIChatGPTAPIBaseURL = oldChatGPTBaseURL }()

	client := newHTTPTestOAuthClient(testOAuthJWT("org_test"), "refresh", time.Now().Add(2*time.Hour).UnixMilli(), "org_test")
	client.History = []Message{{Role: "user", Content: "oauth history"}}

	resp, err := client.SendAgentic(context.Background(), "continue", &AgenticOptions{
		Model:                    "gpt-5.5",
		DisableTools:             true,
		AutoCompaction:           true,
		CompactionTokenThreshold: 1,
		OnCompaction: func(summary string) {
			compactionCallback = summary
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if compactionCallback != "" {
		t.Fatalf("opaque compaction content must not be exposed as summary: %q", compactionCallback)
	}
	if resp.Text != "ok" {
		t.Fatalf("Text = %q, want ok", resp.Text)
	}
}

func TestSendAgentic_ContextLengthExceeded_TriggersForcedCompactionAndRetry(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "tiny.txt")
	if err := os.WriteFile(testFile, []byte("ok\n"), 0644); err != nil {
		t.Fatal(err)
	}

	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		switch requests {
		case 1:
			if _, ok := body["tools"]; !ok {
				t.Fatal("first request should include tools")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			argsJSON, _ := json.Marshal(map[string]string{"file_path": testFile})
			argsStr, _ := json.Marshal(string(argsJSON))
			addedEvt := `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`
			doneEvt := fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":%s}}`, argsStr)
			completedEvt := `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":120,"output_tokens":20}}}`
			_, _ = w.Write([]byte(addedEvt + "\n\n" + doneEvt + "\n\n" + completedEvt + "\n\n"))
		case 2:
			if _, ok := body["tools"]; !ok {
				t.Fatal("overflow request should include tools")
			}
			input := body["input"].([]any)
			foundToolOutput := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "function_call_output" {
					foundToolOutput = true
					break
				}
			}
			if !foundToolOutput {
				t.Fatal("overflow request should include function_call_output")
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"maximum context length exceeded","code":"context_length_exceeded"}}`))
		case 3:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 3 path = %q, want /responses/compact", r.URL.Path)
			}
			if _, ok := body["tools"]; !ok {
				t.Fatal("compaction request should include tools field")
			}
			input := body["input"].([]any)
			foundToolCall := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "function_call" {
					foundToolCall = true
					break
				}
			}
			if !foundToolCall {
				t.Fatal("compaction input should include function_call item")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"Read tiny.txt"},{"type":"compaction","encrypted_content":"forced summary"}]}`))
		case 4:
			input := body["input"].([]any)
			if len(input) < 2 {
				t.Fatalf("input len = %d, want at least 2 after forced compaction", len(input))
			}
			foundCompaction := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "compaction" {
					foundCompaction = true
					break
				}
			}
			if !foundCompaction {
				t.Fatal("retry request should include compaction item")
			}

			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_final\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":7,\"output_tokens\":2}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "Read tiny.txt", &AgenticOptions{
		Model:                    "gpt-5.3-codex",
		WorkDir:                  tmpDir,
		AutoCompaction:           true,
		CompactionTokenThreshold: 200000,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requests != 4 {
		t.Fatalf("requests = %d, want 4", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if resp.Text != "done" {
		t.Fatalf("Text = %q, want done", resp.Text)
	}
}

func TestSendAgentic_ContextLengthExceeded_NoAutoCompactionReturnsError(t *testing.T) {
	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"maximum context length exceeded","code":"context_length_exceeded"}}`))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	_, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model:           "gpt-5.3-codex",
		DisableTools:    true,
		AutoCompaction:  false,
		MaxOutputTokens: 512,
	})
	if err == nil {
		t.Fatal("expected SendAgentic to fail without auto compaction")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "context") {
		t.Fatalf("error = %q, want context-related failure", err.Error())
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

func TestSendAgentic_AutoCompactionMidTurn_UsesObservedInputTokens(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "tiny.txt")
	if err := os.WriteFile(testFile, []byte("ok\n"), 0644); err != nil {
		t.Fatal(err)
	}

	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		w.Header().Set("Content-Type", "text/event-stream")

		switch requests {
		case 1:
			if _, ok := body["tools"]; !ok {
				t.Fatal("first request should include tools")
			}
			argsJSON, _ := json.Marshal(map[string]string{"file_path": testFile})
			argsStr, _ := json.Marshal(string(argsJSON))
			addedEvt := `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`
			doneEvt := fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":%s}}`, argsStr)
			completedEvt := `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":250000,"output_tokens":5}}}`
			_, _ = w.Write([]byte(addedEvt + "\n\n" + doneEvt + "\n\n" + completedEvt + "\n\n"))
		case 2:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 2 path = %q, want /responses/compact", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"Read tiny.txt"},{"type":"compaction","encrypted_content":"usage summary"}]}`))
		case 3:
			input := body["input"].([]any)
			if len(input) < 2 {
				t.Fatalf("input len = %d, want at least 2 after compaction", len(input))
			}
			foundCompaction := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "compaction" {
					foundCompaction = true
					break
				}
			}
			if !foundCompaction {
				t.Fatal("post-compaction input missing compaction item")
			}
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_3\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":7,\"output_tokens\":2}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "Read tiny.txt", &AgenticOptions{
		Model:                    "gpt-5.3-codex",
		WorkDir:                  tmpDir,
		AutoCompaction:           true,
		CompactionTokenThreshold: 200000,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requests != 3 {
		t.Fatalf("requests = %d, want 3", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if resp.Text != "done" {
		t.Fatalf("Text = %q, want done", resp.Text)
	}
}

func TestSendAgentic_AutoCompactionMidTurn_UsesSessionLevelTokenAccounting(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "tiny.txt")
	if err := os.WriteFile(testFile, []byte("ok\n"), 0644); err != nil {
		t.Fatal(err)
	}

	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		w.Header().Set("Content-Type", "text/event-stream")

		switch requests {
		case 1:
			argsJSON, _ := json.Marshal(map[string]string{"file_path": testFile})
			argsStr, _ := json.Marshal(string(argsJSON))
			addedEvt := `data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`
			doneEvt := fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":%s}}`, argsStr)
			// input_tokens stays below threshold, but the full observed session total
			// (input + output) crosses it once we account for the response itself.
			completedEvt := `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":199900,"output_tokens":400}}}`
			_, _ = w.Write([]byte(addedEvt + "\n\n" + doneEvt + "\n\n" + completedEvt + "\n\n"))
		case 2:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 2 path = %q, want /responses/compact", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"Read tiny.txt"},{"type":"compaction","encrypted_content":"session summary"}]}`))
		case 3:
			input := body["input"].([]any)
			if len(input) < 2 {
				t.Fatalf("input len = %d, want at least 2 after compaction", len(input))
			}
			foundCompaction := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "compaction" {
					foundCompaction = true
					break
				}
			}
			if !foundCompaction {
				t.Fatal("post-compaction input missing compaction item")
			}
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_3\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":7,\"output_tokens\":2}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "Read tiny.txt", &AgenticOptions{
		Model:                    "gpt-5.3-codex",
		WorkDir:                  tmpDir,
		AutoCompaction:           true,
		CompactionTokenThreshold: 200000,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requests != 3 {
		t.Fatalf("requests = %d, want 3", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if resp.Text != "done" {
		t.Fatalf("Text = %q, want done", resp.Text)
	}
}

func TestSendAgentic_AutoCompactionMidTurn_UsesLatestSessionTokenBaseline(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "tiny.txt")
	if err := os.WriteFile(testFile, []byte("ok\n"), 0644); err != nil {
		t.Fatal(err)
	}

	requests := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		w.Header().Set("Content-Type", "text/event-stream")

		switch requests {
		case 1, 2:
			if _, ok := body["tools"]; !ok {
				t.Fatalf("request %d should include tools", requests)
			}
			argsJSON, _ := json.Marshal(map[string]string{"file_path": testFile})
			argsStr, _ := json.Marshal(string(argsJSON))
			callID := fmt.Sprintf("call_%d", requests)
			addedEvt := fmt.Sprintf(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"%s","name":"read_file"}}`, callID)
			doneEvt := fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"%s","name":"read_file","arguments":%s}}`, callID, argsStr)
			completedEvt := `data: {"type":"response.completed","response":{"id":"resp_turn","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":70000,"output_tokens":1000}}}`
			_, _ = w.Write([]byte(addedEvt + "\n\n" + doneEvt + "\n\n" + completedEvt + "\n\n"))
		case 3:
			if _, ok := body["tools"]; !ok {
				t.Fatalf("request %d should include tools", requests)
			}
			argsJSON, _ := json.Marshal(map[string]string{"file_path": testFile})
			argsStr, _ := json.Marshal(string(argsJSON))
			callID := fmt.Sprintf("call_%d", requests)
			addedEvt := fmt.Sprintf(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"%s","name":"read_file"}}`, callID)
			doneEvt := fmt.Sprintf(`data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"%s","name":"read_file","arguments":%s}}`, callID, argsStr)
			// The latest observed turn baseline alone should be enough to trigger compaction.
			completedEvt := `data: {"type":"response.completed","response":{"id":"resp_turn","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":205000,"output_tokens":1000}}}`
			_, _ = w.Write([]byte(addedEvt + "\n\n" + doneEvt + "\n\n" + completedEvt + "\n\n"))
		case 4:
			if !strings.HasSuffix(r.URL.Path, "/responses/compact") {
				t.Fatalf("request 4 path = %q, want /responses/compact", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"output":[{"type":"message","role":"user","content":"Read tiny.txt"},{"type":"compaction","encrypted_content":"latest session summary"}]}`))
		case 5:
			input := body["input"].([]any)
			if len(input) < 2 {
				t.Fatalf("input len = %d, want at least 2 after compaction", len(input))
			}
			foundCompaction := false
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "compaction" {
					foundCompaction = true
					break
				}
			}
			if !foundCompaction {
				t.Fatal("post-compaction input missing compaction item")
			}
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_final\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":7,\"output_tokens\":2}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request %d", requests)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "Read tiny.txt", &AgenticOptions{
		Model:                    "gpt-5.3-codex",
		WorkDir:                  tmpDir,
		AutoCompaction:           true,
		CompactionTokenThreshold: 200000,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requests != 5 {
		t.Fatalf("requests = %d, want 5", requests)
	}
	if !resp.Compacted {
		t.Fatal("expected response to report compaction")
	}
	if resp.Text != "done" {
		t.Fatalf("Text = %q, want done", resp.Text)
	}
}

func TestAgenticSessionTokenLedger_ProjectedTokens(t *testing.T) {
	ledger := &agenticSessionTokenLedger{}

	localItems := []any{
		agenticInputItem{
			"type":    "function_call_output",
			"call_id": "call_1",
			"output":  strings.Repeat("A", 40),
		},
	}

	if got := ledger.projectedTokens(localItems); got != estimateInputItemsTokens(localItems) {
		t.Fatalf("projectedTokens without observed baseline = %d, want %d", got, estimateInputItemsTokens(localItems))
	}

	ledger.observeTurn(&agenticTurnResult{inputTokens: 120, outputTokens: 30})
	want := 150 + estimateInputItemsTokens(localItems)
	if got := ledger.projectedTokens(localItems); got != want {
		t.Fatalf("projectedTokens with observed baseline = %d, want %d", got, want)
	}

	ledger.observeTurn(&agenticTurnResult{inputTokens: 80, outputTokens: 20})
	want = 100 + estimateInputItemsTokens(localItems)
	if got := ledger.projectedTokens(localItems); got != want {
		t.Fatalf("projectedTokens with latest observed total = %d, want %d", got, want)
	}

	ledger.reset()
	if got := ledger.projectedTokens(localItems); got != estimateInputItemsTokens(localItems) {
		t.Fatalf("projectedTokens after reset = %d, want %d", got, estimateInputItemsTokens(localItems))
	}
}

func TestTruncateToolOutputForModelInput_UsesTokenLimit(t *testing.T) {
	limit := 100
	input := strings.Repeat("x", 2000)
	got := truncateToolOutputForModelInput(input, limit)
	if got == input {
		t.Fatal("expected output to be truncated")
	}

	maxBytes := tokenestimate.ByteBudget(normalizedToolOutputTokenLimit(limit))
	if len(got) > maxBytes || len(got) <= limit {
		t.Fatalf("truncated output bytes=%d, want > %d and <= %d", len(got), limit, maxBytes)
	}
	if !strings.Contains(got, "Tool output truncated to fit model context") {
		t.Fatalf("expected truncation marker in output, got: %q", got)
	}
	utf8Output := truncateToolOutputForModelInput(strings.Repeat("é", 1000), limit)
	if !utf8.ValidString(utf8Output) || len(utf8Output) > maxBytes {
		t.Fatalf("UTF-8 output valid=%v bytes=%d, want <= %d", utf8.ValidString(utf8Output), len(utf8Output), maxBytes)
	}
}

func TestSendAgentic_ToolOutputTruncatedOnlyForModelInput(t *testing.T) {
	const (
		tokenLimit = 100
		callID     = "call_1"
	)
	largeOutput := strings.Repeat("abcdefghijklmnopqrstuvwxyz", 1200)

	requestCount := 0
	var modelInputOutput, callbackOutput string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++

		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Fatalf("decode body: %v", err)
		}

		w.Header().Set("Content-Type", "text/event-stream")

		switch requestCount {
		case 1:
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"bash\"}}\n\n" +
					"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"bash\",\"arguments\":\"{\\\"command\\\": \\\"echo hi\\\"}\"}}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n",
			))
		case 2:
			input, ok := reqBody["input"].([]any)
			if !ok {
				t.Fatalf("request input has unexpected type %T", reqBody["input"])
			}
			for _, raw := range input {
				item, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if item["type"] == "function_call_output" && item["call_id"] == callID {
					modelInputOutput = stringFromAny(item["output"])
				}
			}
			if modelInputOutput == "" {
				t.Fatal("expected function_call_output in request 2 input")
			}
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_2\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n",
			))
		default:
			t.Fatalf("unexpected request count %d", requestCount)
		}
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "run command", &AgenticOptions{
		Model:                "gpt-5.3-codex",
		ToolOutputTokenLimit: tokenLimit,
		OnToolResult:         func(_ string, output string, _ bool) { callbackOutput = output },
		ToolExecutor: func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
			if name != "bash" {
				t.Fatalf("unexpected tool call %q", name)
			}
			return largeOutput, false, nil
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if requestCount != 2 {
		t.Fatalf("requestCount = %d, want 2", requestCount)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("tool calls = %d, want 1", len(resp.ToolCalls))
	}
	if callbackOutput != largeOutput {
		t.Fatal("callback should retain full tool output")
	}
	if modelInputOutput != tokenestimate.ToolOutputForModelInput(largeOutput, tokenLimit) {
		t.Fatal("model output does not match shared truncation policy")
	}
	if resp.ToolCalls[0].Output != largeOutput {
		t.Fatalf("stored tool output should remain full length: got=%d want=%d", len(resp.ToolCalls[0].Output), len(largeOutput))
	}
	if len(modelInputOutput) >= len(largeOutput) {
		t.Fatalf("model input output should be truncated: got=%d full=%d", len(modelInputOutput), len(largeOutput))
	}
	if !strings.Contains(modelInputOutput, "Tool output truncated to fit model context") {
		t.Fatalf("missing truncation marker in model input output: %q", modelInputOutput)
	}

	maxChars := normalizedToolOutputTokenLimit(tokenLimit) * 4
	if len([]rune(modelInputOutput)) > maxChars {
		t.Fatalf("model input output len=%d, want <= %d", len([]rune(modelInputOutput)), maxChars)
	}
}

func TestEstimateInputItemsTokens_LargeTranscript(t *testing.T) {
	inputItems := []any{
		agenticInputItem{
			"type":    "message",
			"role":    "user",
			"content": strings.Repeat("A", DefaultCompactionThreshold*4),
		},
	}

	if tokens := estimateInputItemsTokens(inputItems); tokens < DefaultCompactionThreshold {
		t.Fatalf("expected large transcript estimate, got %d tokens", tokens)
	}
}

func TestEstimateInputItemsTokens_SmallTranscript(t *testing.T) {
	inputItems := []any{
		agenticInputItem{
			"type":    "message",
			"role":    "user",
			"content": "Investigate the bug.",
		},
	}

	if estimateInputItemsTokens(inputItems) >= DefaultCompactionThreshold {
		t.Fatal("did not expect compaction for a small transcript")
	}
}

func TestOpenAIAutoCompactionTokenLimit_UsesEffectiveContextPercent(t *testing.T) {
	got := openAIAutoCompactionTokenLimit("gpt-5.3-codex")
	want := (272000 * 90) / 100
	if got != want {
		t.Fatalf("openAIAutoCompactionTokenLimit = %d, want %d", got, want)
	}
}

func TestOpenAIAutoCompactionTokenLimit_GPT56UsesExpandedContext(t *testing.T) {
	for _, model := range []string{"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna"} {
		t.Run(model, func(t *testing.T) {
			got := openAIAutoCompactionTokenLimit(model)
			want := (272000 * 90) / 100
			if got != want {
				t.Fatalf("openAIAutoCompactionTokenLimit(%q) = %d, want %d", model, got, want)
			}
		})
	}
}

func TestOpenAIAutoCompactionTokenLimit_GPT6AstraUsesFullContext(t *testing.T) {
	got := openAIAutoCompactionTokenLimit("gpt-6-astra")
	want := (272000 * 90) / 100
	if got != want {
		t.Fatalf("openAIAutoCompactionTokenLimit(gpt-6-astra) = %d, want %d", got, want)
	}
}

func TestOpenAIAutoCompactionTokenLimit_GPT61UsesCodexEffectiveContext(t *testing.T) {
	for _, model := range []string{"gpt-6.1-sol", "gpt-6.1-terra"} {
		if got := openAIAutoCompactionTokenLimit(model); got != 450000 {
			t.Errorf("openAIAutoCompactionTokenLimit(%q) = %d, want 450000", model, got)
		}
	}
}

func TestOpenAIAutoCompactionTokenLimit_GPT6SolLunaUseCodexEffectiveContext(t *testing.T) {
	for _, model := range []string{"gpt-6-sol", "gpt-6-luna"} {
		t.Run(model, func(t *testing.T) {
			got := openAIAutoCompactionTokenLimit(model)
			want := (272000 * 90) / 100
			if got != want {
				t.Fatalf("openAIAutoCompactionTokenLimit(%q) = %d, want %d", model, got, want)
			}
		})
	}
}

func TestNormalizedCompactionThresholdForModel_CapsToModelLimit(t *testing.T) {
	modelLimit := openAIAutoCompactionTokenLimit("gpt-5.3-codex")
	got := normalizedCompactionThresholdForModel(modelLimit+50000, "gpt-5.3-codex")
	if got != modelLimit {
		t.Fatalf("normalizedCompactionThresholdForModel = %d, want %d", got, modelLimit)
	}
}

func TestIsCodexGeneratedInputItem_CoversToolCallTypes(t *testing.T) {
	tests := []struct {
		name string
		item map[string]any
		want bool
	}{
		{
			name: "function_call",
			item: map[string]any{"type": "function_call"},
			want: true,
		},
		{
			name: "function_call_output",
			item: map[string]any{"type": "function_call_output"},
			want: true,
		},
		{
			name: "tool_search_call",
			item: map[string]any{"type": "tool_search_call"},
			want: true,
		},
		{
			name: "custom_tool_call_output",
			item: map[string]any{"type": "custom_tool_call_output"},
			want: true,
		},
		{
			name: "developer_message",
			item: map[string]any{"type": "message", "role": "developer"},
			want: true,
		},
		{
			name: "user_message",
			item: map[string]any{"type": "message", "role": "user"},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isCodexGeneratedInputItem(tt.item)
			if got != tt.want {
				t.Fatalf("isCodexGeneratedInputItem(%v) = %v, want %v", tt.item, got, tt.want)
			}
		})
	}
}

func TestTrimCompactionInputItemsToFitContextWindow_UsesConfiguredWindowForUnknownModel(t *testing.T) {
	objective := agenticInputItem{"type": "message", "role": "user", "content": strings.Repeat("dense!", 2000)}
	latest := agenticInputItem{"type": "message", "role": "user", "content": "latest"}
	items := []any{objective, agenticInputItem{"type": "message", "role": "user", "content": "older removable message"}, latest}
	got, err := trimCompactionInputItemsToFitContextWindow(items, nil, "", "unknown-first-party-model", 4096)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal([]any{objective, latest})
	actual, _ := json.Marshal(got)
	if string(actual) != string(want) {
		t.Fatal("small configured window must remove eligible history but preserve protected messages")
	}
}

func TestTrimCompactionInputItemsToFitContextWindow_RemovesPairedFunctionCallAndOutput(t *testing.T) {
	inputItems := []any{
		agenticInputItem{"type": "message", "role": "user", "content": "Task objective"},
		agenticInputItem{"type": "function_call", "call_id": "call_pair", "name": "read_file", "arguments": strings.Repeat("A", 12000)},
		agenticInputItem{"type": "function_call_output", "call_id": "call_pair", "output": "small result"},
	}

	trimmed, err := trimCompactionInputItemsToFitContextWindow(inputItems, nil, "", "unknown-model", 20000)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range trimmed {
		item, _ := raw.(map[string]any)
		if item["call_id"] == "call_pair" {
			t.Fatalf("paired tool item survived compaction trimming: %#v", trimmed)
		}
	}
}

func TestTrimCompactionInputItemsToFitContextWindow_DoesNotOrphanProtectedToolPairThroughFallback(t *testing.T) {
	items := []any{
		agenticInputItem{"type": "function_call", "call_id": "call_pair", "name": "read_file", "arguments": strings.Repeat("A", 5000)},
		agenticInputItem{"type": "function_call_output", "call_id": "call_pair", "output": "small result"},
		agenticInputItem{"type": "function_call", "call_id": "trailing", "name": "bash", "arguments": `{}`},
	}
	window := contextWindowForSafeInputBudget(estimateCompactionRequestTokens(items, nil, "") + 31)
	got, err := trimCompactionInputItemsToFitContextWindow(items, nil, "", "unknown-model", window)
	if err != nil {
		t.Fatal(err)
	}
	require.Equal(t, items, got, "preserve the original tool pair and the protected latest item intact")
}

func TestTrimCompactionInputItemsToFitContextWindow_TrimsTrailingFunctionCall(t *testing.T) {
	inputItems := []any{
		agenticInputItem{
			"type":    "message",
			"role":    "user",
			"content": "Task objective: diagnose compaction behavior",
		},
		agenticInputItem{
			"type":      "function_call",
			"call_id":   "call_1",
			"name":      "read_file",
			"arguments": `{"file_path":"MEMORY.md","padding":"` + strings.Repeat("A", 1_200_000) + `"}`,
		},
	}

	trimmed, err := trimCompactionInputItemsToFitContextWindow(inputItems, nil, "", "gpt-5.3-codex")
	if err != nil {
		t.Fatal(err)
	}
	if len(trimmed) != 1 {
		t.Fatalf("trimmed len = %d, want 1", len(trimmed))
	}
	first, ok := trimmed[0].(map[string]any)
	if !ok {
		t.Fatalf("trimmed[0] type = %T, want map[string]any", trimmed[0])
	}
	if got := first["type"]; got != "message" {
		t.Fatalf("trimmed[0].type = %v, want message", got)
	}
}

func TestTrimCompactionInputItemsToFitContextWindow_PreservesOversizedProtectedMessage(t *testing.T) {
	content := strings.Repeat("!", 2_664_043)
	input := []any{agenticInputItem{"type": "message", "role": "user", "content": content}}
	trimmed, err := trimCompactionInputItemsToFitContextWindow(input, nil, strings.Repeat("system", 1000), "gpt-5.3-codex")
	if err != nil {
		t.Fatal(err)
	}
	if len(trimmed) != 1 || trimmed[0].(map[string]any)["content"] != content {
		t.Fatal("oversized protected message must be sent unchanged")
	}
	if input[0].(map[string]any)["content"] != content {
		t.Fatal("protected message was modified")
	}
}

func TestTrimCompactionInputItemsToFitContextWindow_PreservesObjectiveAndRecentContext(t *testing.T) {
	inputItems := []any{
		agenticInputItem{
			"type":    "message",
			"role":    "user",
			"content": "Task objective: diagnose compaction behavior",
		},
		agenticInputItem{
			"type":      "function_call",
			"call_id":   "call_1",
			"name":      "read_file",
			"arguments": `{"file_path":"MEMORY.md","padding":"` + strings.Repeat("A", 900_000) + `"}`,
		},
		agenticInputItem{
			"type":    "function_call_output",
			"call_id": "call_1",
			"output":  strings.Repeat("B", 900_000),
		},
		agenticInputItem{
			"type":    "message",
			"role":    "assistant",
			"content": "Latest context: reviewing compaction handoff and next fix.",
		},
	}

	trimmed, err := trimCompactionInputItemsToFitContextWindow(inputItems, nil, "", "gpt-5.3-codex")
	if err != nil {
		t.Fatal(err)
	}
	if len(trimmed) >= len(inputItems) {
		t.Fatalf("expected compaction input to be trimmed; len=%d original=%d", len(trimmed), len(inputItems))
	}
	if estimateCompactionRequestTokens(trimmed, nil, "") > 272000 {
		t.Fatalf("trimmed payload should fit context window; estimated tokens=%d", estimateCompactionRequestTokens(trimmed, nil, ""))
	}

	first, ok := trimmed[0].(map[string]any)
	if !ok {
		t.Fatalf("trimmed[0] type = %T, want map[string]any", trimmed[0])
	}
	if got := first["type"]; got != "message" {
		t.Fatalf("trimmed[0].type = %v, want message", got)
	}
	if got := first["role"]; got != "user" {
		t.Fatalf("trimmed[0].role = %v, want user", got)
	}

	last, ok := trimmed[len(trimmed)-1].(map[string]any)
	if !ok {
		t.Fatalf("trimmed[last] type = %T, want map[string]any", trimmed[len(trimmed)-1])
	}
	if got := last["type"]; got != "message" {
		t.Fatalf("trimmed[last].type = %v, want message", got)
	}
	if got := last["role"]; got != "assistant" {
		t.Fatalf("trimmed[last].role = %v, want assistant", got)
	}
}

func TestAgenticContinuationPreflightUsesByteEstimate(t *testing.T) {
	items := []any{map[string]any{"type": "function_call", "arguments": strings.Repeat("{}", 4000)}}
	opts := &AgenticOptions{Model: "custom", ContextWindow: 6000, MaxOutputTokens: 1000}
	if err := ensureOpenAIAgenticRequestFits(items, nil, opts); err != nil {
		t.Fatalf("moderate ASCII payload should fit: %v", err)
	}
	items[0].(map[string]any)["arguments"] = strings.Repeat("{}", 10000)
	if err := ensureOpenAIAgenticRequestFits(items, nil, opts); err == nil || !llmcontracts.ErrorIs(err, llmcontracts.ErrorContextWindowExceeded) {
		t.Fatalf("err=%v, want typed rejection for oversized payload", err)
	}
}

func TestToolDefinitionMarshal(t *testing.T) {
	tools := DefaultTools()
	if len(tools) == 0 {
		t.Fatal("expected at least one tool")
	}

	for _, tool := range tools {
		if tool.Type != "function" {
			t.Errorf("tool %s type = %q, want function", tool.Name, tool.Type)
		}
		if tool.Name == "" {
			t.Errorf("tool has empty name")
		}

		data, err := json.Marshal(tool)
		if err != nil {
			t.Fatalf("marshal tool %s: %v", tool.Name, err)
		}

		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("unmarshal tool %s: %v", tool.Name, err)
		}

		if m["type"] != "function" {
			t.Errorf("tool %s JSON type = %v, want function", tool.Name, m["type"])
		}
		if m["name"] == nil || m["name"] == "" {
			t.Error("name is empty")
		}
		if m["description"] == nil || m["description"] == "" {
			t.Error("description is empty")
		}
		if m["parameters"] == nil {
			t.Error("parameters is nil")
		}
	}
}

func TestAgenticResponse_UpdatesHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Response text\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	_, err := client.SendAgentic(context.Background(), "Hello", &AgenticOptions{
		Model:        "gpt-5.3-codex",
		DisableTools: true,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}

	if len(client.History) != 3 {
		t.Fatalf("history len = %d, want 3", len(client.History))
	}
	if !strings.HasPrefix(client.History[0].Content, "<openvibely_execution_environment>") {
		t.Fatal("missing persisted environment")
	}
	client.History = client.History[1:]
	if client.History[0].Role != "user" || client.History[0].Content != "Hello" {
		t.Errorf("history[0] = %+v", client.History[0])
	}
	if client.History[1].Role != "assistant" || client.History[1].Content != "Response text" {
		t.Errorf("history[1] = %+v", client.History[1])
	}
}

func TestSendAgentic_DisableToolsWithExtraTools(t *testing.T) {
	// Verify that when DisableTools=true, ExtraTools are also excluded
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		json.Unmarshal(body, &reqBody)

		// Verify no tools in request (neither built-in nor extra)
		if _, ok := reqBody["tools"]; ok {
			t.Error("expected no tools when DisableTools=true, even with ExtraTools provided")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done.\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model:        "gpt-5.3-codex",
		DisableTools: true,
		ExtraTools: []ToolDefinition{
			{
				Type:        "function",
				Name:        "test_tool",
				Description: "A test MCP tool",
			},
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "Done." {
		t.Errorf("Text = %q", resp.Text)
	}
}

func TestSendAgentic_ToolFilterRemovesDeniedToolsFromRequest(t *testing.T) {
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
			seen[fmt.Sprint(tool["name"])] = true
		}
		if !seen["memory_view"] {
			t.Fatalf("expected memory_view only, got %#v", seen)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done.\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model: "gpt-5.3-codex",
		ExtraTools: []ToolDefinition{
			{
				Type:        "function",
				Name:        "memory_view",
				Description: "Load an authorized selected memory",
			},
		},
		ToolFilter: func(name string) bool { return name == "memory_view" }})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "Done." {
		t.Errorf("Text = %q", resp.Text)
	}
}

func TestSendAgentic_SkipDefaultToolsUsesOnlyExtraTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]any
		_ = json.Unmarshal(body, &reqBody)

		tools, ok := reqBody["tools"].([]any)
		if !ok || len(tools) != 1 {
			t.Fatalf("expected exactly one extra tool, got %#v", reqBody["tools"])
		}
		tool, _ := tools[0].(map[string]any)
		if tool["name"] != "memory_read" {
			t.Fatalf("expected only runtime tool, got %#v", tool)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done.\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model:            "gpt-5.3-codex",
		SkipDefaultTools: true,
		ExtraTools: []ToolDefinition{
			{
				Type:        "function",
				Name:        "memory_read",
				Description: "Read memory",
			},
		},
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "Done." {
		t.Errorf("Text = %q", resp.Text)
	}
}

func TestOpenAIModelSupportsWebSearch(t *testing.T) {
	tests := []struct {
		model    string
		expected bool
	}{
		{"gpt-6-astra", true},
		{"gpt-6.1-sol", true},
		{"gpt-6-sol", true},
		{"gpt-6-luna", true},
		{"gpt-5.6-sol", true},
		{"gpt-5.6-terra", true},
		{"gpt-5.6-luna", true},
		{"gpt-5.4", true},
		{"gpt-5.4-mini", true},
		{"GPT-5.4", true},
		{"gpt-5.3-codex", true},
		{"gpt-5.3", false},
		{"gpt-5.2", false},
		{"gpt-5.2-mini", false},
		{"gpt-4o", false},
		{"gpt-4o-mini", false},
		{"gpt-4.1", false},
		{"o3", false},
		{"o3-mini", false},
		{"", false},
	}
	for _, tt := range tests {
		got := openAIModelSupportsWebSearch(tt.model)
		if got != tt.expected {
			t.Errorf("openAIModelSupportsWebSearch(%q) = %v, want %v", tt.model, got, tt.expected)
		}
	}
}

func TestIsProviderNativeOutputItem(t *testing.T) {
	tests := []struct {
		itemType string
		expected bool
	}{
		{"web_search_call", true},
		{"tool_search_call", true},
		{"Web_Search_Call", true},
		{"function_call", false},
		{"message", false},
		{"reasoning", false},
		{"", false},
	}
	for _, tt := range tests {
		got := isProviderNativeOutputItem(tt.itemType)
		if got != tt.expected {
			t.Errorf("isProviderNativeOutputItem(%q) = %v, want %v", tt.itemType, got, tt.expected)
		}
	}
}

func TestSendAgentic_WebSearchToolIncluded(t *testing.T) {
	// Verify that web_search is added to the tools payload
	// when WebSearchEnabled=true and model supports it.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]interface{}
		if err := json.Unmarshal(body, &reqBody); err != nil {
			t.Errorf("unmarshal: %v", err)
		}
		tools, ok := reqBody["tools"].([]interface{})
		if !ok {
			t.Fatal("expected tools array in request")
		}
		// Should have default tools + web_search
		foundWebSearch := false
		for _, tool := range tools {
			toolMap, ok := tool.(map[string]interface{})
			if !ok {
				continue
			}
			if toolMap["type"] == openAIWebSearchToolType {
				foundWebSearch = true
			}
		}
		if !foundWebSearch {
			t.Errorf("expected %q tool in request, not found", openAIWebSearchToolType)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Found it.\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	resp, err := client.SendAgentic(context.Background(), "search for Go docs", &AgenticOptions{
		Model:            "gpt-5.3-codex",
		WebSearchEnabled: true,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "Found it." {
		t.Errorf("Text = %q, want %q", resp.Text, "Found it.")
	}
}

func TestSendAgentic_WebSearchNotIncludedForUnsupportedModel(t *testing.T) {
	// Verify that web_search is NOT added when the model doesn't support it.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]interface{}
		if err := json.Unmarshal(body, &reqBody); err != nil {
			t.Errorf("unmarshal: %v", err)
		}
		tools, ok := reqBody["tools"].([]interface{})
		if !ok {
			// No tools array is also fine for unsupported model
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done.\"}\n\n" +
					"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-4o\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
			))
			return
		}
		for _, tool := range tools {
			toolMap, ok := tool.(map[string]interface{})
			if !ok {
				continue
			}
			if toolMap["type"] == openAIWebSearchToolType {
				t.Errorf("%q should NOT be in request for unsupported model", openAIWebSearchToolType)
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done.\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-4o\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldBaseURL := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIAPIBaseURL = oldBaseURL }()

	client := newHTTPTestAPIKeyClient("sk-test")
	_, err := client.SendAgentic(context.Background(), "test", &AgenticOptions{
		Model:            "gpt-4o",
		WebSearchEnabled: true, // enabled, but model doesn't support it
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
}

func TestSendAgentic_WebSearchToolIncluded_OAuthPath(t *testing.T) {
	// Regression: ChatGPT OAuth codex endpoint rejects legacy
	// "web_search_preview", so ensure we send "web_search".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var reqBody map[string]interface{}
		if err := json.Unmarshal(body, &reqBody); err != nil {
			t.Errorf("unmarshal: %v", err)
		}
		tools, ok := reqBody["tools"].([]interface{})
		if !ok {
			t.Fatal("expected tools array in request")
		}
		foundWebSearch := false
		foundLegacy := false
		for _, tool := range tools {
			toolMap, ok := tool.(map[string]interface{})
			if !ok {
				continue
			}
			if toolMap["type"] == openAIWebSearchToolType {
				foundWebSearch = true
			}
			if toolMap["type"] == "web_search_preview" {
				foundLegacy = true
			}
		}
		if !foundWebSearch {
			t.Errorf("expected %q tool in request, not found", openAIWebSearchToolType)
		}
		if foundLegacy {
			t.Error("did not expect legacy web_search_preview tool type on OAuth path")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"Done.\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"gpt-5.3-codex\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n",
		))
	}))
	defer srv.Close()

	oldChatGPTBaseURL := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIChatGPTAPIBaseURL = oldChatGPTBaseURL }()

	client := newHTTPTestOAuthClient("oauth-token", "refresh-token", time.Now().Add(2*time.Hour).UnixMilli(), "acct_123")
	resp, err := client.SendAgentic(context.Background(), "search for go docs", &AgenticOptions{
		Model:            "gpt-5.3-codex",
		WebSearchEnabled: true,
	})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "Done." {
		t.Errorf("Text = %q, want %q", resp.Text, "Done.")
	}
}

func TestParseAgenticStream_WebSearchCall(t *testing.T) {
	// Simulate a stream with a web_search_call output item.
	stream := buildSSE([]string{
		`{"type":"response.output_text.delta","delta":"Let me search for that."}`,
		`{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws_1","status":"completed","results":[{"title":"Go Docs","url":"https://go.dev/doc","snippet":"Official Go documentation"}]}}`,
		`{"type":"response.output_text.delta","delta":" Here's what I found."}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":20,"output_tokens":15}}}`,
	})

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// web_search_call should be in outputItems but NOT in toolCalls
	if len(result.toolCalls) != 0 {
		t.Errorf("expected 0 tool calls, got %d (web search should not create tool calls)", len(result.toolCalls))
	}

	// Should have the web_search_call in outputItems
	foundWebSearch := false
	for _, item := range result.outputItems {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if stringFromAny(m["type"]) == "web_search_call" {
			foundWebSearch = true
			break
		}
	}
	if !foundWebSearch {
		t.Error("expected web_search_call in outputItems")
	}
}

func TestParseAgenticStream_WebSearchWithFunctionCall(t *testing.T) {
	// Verify that web_search_call items coexist with function_call items.
	stream := buildSSE([]string{
		`{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws_1","status":"completed","results":[]}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","call_id":"call_1","name":"read_file"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"read_file","arguments":"{\"file_path\":\"main.go\"}"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":10,"output_tokens":8}}}`,
	})

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Should have 1 function_call tool call
	if len(result.toolCalls) != 1 {
		t.Errorf("expected 1 tool call, got %d", len(result.toolCalls))
	}
	if result.toolCalls[0].Name != "read_file" {
		t.Errorf("tool call name = %q, want read_file", result.toolCalls[0].Name)
	}

	// Should have both items in outputItems
	webSearchCount := 0
	functionCallCount := 0
	for _, item := range result.outputItems {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch stringFromAny(m["type"]) {
		case "web_search_call":
			webSearchCount++
		case "function_call":
			functionCallCount++
		}
	}
	if webSearchCount != 1 {
		t.Errorf("expected 1 web_search_call in outputItems, got %d", webSearchCount)
	}
	if functionCallCount != 1 {
		t.Errorf("expected 1 function_call in outputItems, got %d", functionCallCount)
	}
}

func TestParseAgenticStream_WebSearchCallEmitsToolCallbacks(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"golang context cancellation","sources":[{"url":"https://go.dev"}]}}}`,
		`{"type":"response.output_text.delta","delta":"Found useful results."}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":11,"output_tokens":7}}}`,
	})

	var (
		toolUseCount    int
		toolResultCount int
		useName         string
		useInput        json.RawMessage
		resultName      string
		resultOutput    string
		resultIsError   bool
	)

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStreamWithToolCallbacks(
		strings.NewReader(stream),
		nil,
		nil,
		func(name string, input json.RawMessage) {
			toolUseCount++
			useName = name
			useInput = append(json.RawMessage{}, input...)
		},
		func(name string, output string, isError bool) {
			toolResultCount++
			resultName = name
			resultOutput = output
			resultIsError = isError
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.toolCalls) != 0 {
		t.Fatalf("expected 0 local tool calls for provider-native web search, got %d", len(result.toolCalls))
	}
	if toolUseCount != 1 {
		t.Fatalf("toolUseCount = %d, want 1", toolUseCount)
	}
	if toolResultCount != 1 {
		t.Fatalf("toolResultCount = %d, want 1", toolResultCount)
	}
	if useName != "web_search" {
		t.Errorf("useName = %q, want web_search", useName)
	}
	if resultName != "web_search" {
		t.Errorf("resultName = %q, want web_search", resultName)
	}
	if resultIsError {
		t.Error("resultIsError = true, want false")
	}
	if !strings.Contains(resultOutput, "status: completed") {
		t.Errorf("resultOutput = %q, expected status marker", resultOutput)
	}

	var inputMap map[string]any
	if err := json.Unmarshal(useInput, &inputMap); err != nil {
		t.Fatalf("unmarshal useInput: %v", err)
	}
	if inputMap["query"] != "golang context cancellation" {
		t.Errorf("query = %v, want %q", inputMap["query"], "golang context cancellation")
	}
}

func TestParseAgenticStream_WebSearchCallUsesAddedDetailsForToolUse(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"web_search_call","id":"ws_1","status":"in_progress","action":{"type":"search","query":"summarize crunchydata wal recovery","sources":[{"url":"https://www.crunchydata.com/blog/postgres-is-out-of-disk-and-how-to-recover-the-dos-and-donts"}]}}}`,
		`{"type":"response.output_item.done","item":{"type":"web_search_call","id":"ws_1","status":"completed"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":12,"output_tokens":4}}}`,
	})

	var (
		toolUseCount    int
		toolResultCount int
		useInput        json.RawMessage
		resultOutput    string
	)

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	_, err := client.parseAgenticStreamWithToolCallbacks(
		strings.NewReader(stream),
		nil,
		nil,
		func(_ string, input json.RawMessage) {
			toolUseCount++
			useInput = append(json.RawMessage{}, input...)
		},
		func(_ string, output string, _ bool) {
			toolResultCount++
			resultOutput = output
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	if toolUseCount != 1 {
		t.Fatalf("toolUseCount = %d, want 1", toolUseCount)
	}
	if toolResultCount != 1 {
		t.Fatalf("toolResultCount = %d, want 1", toolResultCount)
	}

	var inputMap map[string]any
	if err := json.Unmarshal(useInput, &inputMap); err != nil {
		t.Fatalf("unmarshal useInput: %v", err)
	}
	if inputMap["query"] != "summarize crunchydata wal recovery" {
		t.Errorf("query = %v, want %q", inputMap["query"], "summarize crunchydata wal recovery")
	}
	if inputMap["url"] != "https://www.crunchydata.com/blog/postgres-is-out-of-disk-and-how-to-recover-the-dos-and-donts" {
		t.Errorf("url = %v", inputMap["url"])
	}
	if !strings.Contains(resultOutput, "status: completed") {
		t.Errorf("resultOutput = %q, expected status marker", resultOutput)
	}
	if strings.Contains(resultOutput, "url=") || strings.Contains(resultOutput, "query=") {
		t.Errorf("resultOutput should not include serialized detail tuples: %q", resultOutput)
	}
}

func TestParseAgenticStream_WebSearchCallUsesDoneDetailsWhenAddedIsSparse(t *testing.T) {
	stream := buildSSE([]string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"web_search_call","id":"ws_2","status":"in_progress","action":{"type":"search"}}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"web_search_call","id":"ws_2","status":"completed","action":{"type":"search","query":"openvibely web search url display"}}}`,
		`{"type":"response.completed","response":{"id":"resp_2","status":"completed","model":"gpt-5.3-codex","usage":{"input_tokens":9,"output_tokens":3}}}`,
	})

	var (
		toolUseCount int
		useInput     json.RawMessage
	)

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	_, err := client.parseAgenticStreamWithToolCallbacks(
		strings.NewReader(stream),
		nil,
		nil,
		func(_ string, input json.RawMessage) {
			toolUseCount++
			useInput = append(json.RawMessage{}, input...)
		},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	if toolUseCount != 1 {
		t.Fatalf("toolUseCount = %d, want 1", toolUseCount)
	}

	var inputMap map[string]any
	if err := json.Unmarshal(useInput, &inputMap); err != nil {
		t.Fatalf("unmarshal useInput: %v", err)
	}
	if inputMap["query"] != "openvibely web search url display" {
		t.Errorf("query = %v", inputMap["query"])
	}
}

func TestLegacyToolCallsUnaffectedByWebSearch(t *testing.T) {
	// Regression test: ensure normal function call behavior is unaffected
	// when WebSearchEnabled is false.
	stream := buildSSE([]string{
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"call_1","name":"bash"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"command\":\"echo hello\"}"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-4o","usage":{"input_tokens":5,"output_tokens":3}}}`,
	})

	client := &Client{auth: &StoredAuth{APIKey: "test"}}
	result, err := client.parseAgenticStream(strings.NewReader(stream), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.toolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(result.toolCalls))
	}
	if result.toolCalls[0].Name != "bash" {
		t.Errorf("name = %q, want bash", result.toolCalls[0].Name)
	}
	if result.toolCalls[0].Arguments != `{"command":"echo hello"}` {
		t.Errorf("args = %q", result.toolCalls[0].Arguments)
	}
}

func TestSendAgenticTurnRecoversOAuthUnauthorizedAndRetries(t *testing.T) {
	var seenAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		if len(seenAuth) == 1 {
			http.Error(w, `{"error":"expired"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, buildSSE([]string{
			`{"type":"response.output_text.delta","delta":"ok"}`,
			`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-test","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		}))
	}))
	defer srv.Close()

	oldChatGPTBaseURL := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIChatGPTAPIBaseURL = oldChatGPTBaseURL }()

	client := newHTTPTestOAuthClient("old-token", "old-refresh", time.Now().Add(24*time.Hour).UnixMilli(), "acct")
	client.SetOAuthUnauthorizedHandler(func(ctx context.Context, tokenUsed string) (OAuthTokens, bool, error) {
		if tokenUsed != "old-token" {
			t.Fatalf("tokenUsed = %q", tokenUsed)
		}
		return OAuthTokens{AccessToken: "new-token", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(2 * time.Hour).UnixMilli(), AccountID: "acct"}, true, nil
	})

	resp, err := client.SendAgentic(context.Background(), "hello", &AgenticOptions{Model: "gpt-test", MaxTurns: 1, DisableTools: true})
	if err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if resp.Text != "ok" {
		t.Fatalf("Text = %q", resp.Text)
	}
	if len(seenAuth) != 2 {
		t.Fatalf("requests = %d, want 2", len(seenAuth))
	}
	if seenAuth[0] != "Bearer old-token" || seenAuth[1] != "Bearer new-token" {
		t.Fatalf("auth headers = %#v", seenAuth)
	}
	if client.CurrentAuth().Token != "new-token" || client.CurrentAuth().RefreshToken != "new-refresh" {
		t.Fatalf("client auth not updated: %#v", client.CurrentAuth())
	}
}

func TestSendRecoversOAuthUnauthorizedAndRetries(t *testing.T) {
	var seenAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		if len(seenAuth) == 1 {
			http.Error(w, `{"error":"expired"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, buildSSE([]string{
			`{"type":"response.output_text.delta","delta":"ok"}`,
			`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-test","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		}))
	}))
	defer srv.Close()

	oldChatGPTBaseURL := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL + "/"
	defer func() { OpenAIChatGPTAPIBaseURL = oldChatGPTBaseURL }()

	client := newHTTPTestOAuthClient("old-token", "old-refresh", time.Now().Add(24*time.Hour).UnixMilli(), "acct")
	client.SetOAuthUnauthorizedHandler(func(ctx context.Context, tokenUsed string) (OAuthTokens, bool, error) {
		if tokenUsed != "old-token" {
			t.Fatalf("tokenUsed = %q", tokenUsed)
		}
		return OAuthTokens{AccessToken: "new-token", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(2 * time.Hour).UnixMilli(), AccountID: "acct"}, true, nil
	})

	resp, err := client.Send(context.Background(), "hello", &SendOptions{Model: "gpt-test"})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if resp.Text != "ok" {
		t.Fatalf("Text = %q", resp.Text)
	}
	if len(seenAuth) != 2 {
		t.Fatalf("requests = %d, want 2", len(seenAuth))
	}
	if seenAuth[0] != "Bearer old-token" || seenAuth[1] != "Bearer new-token" {
		t.Fatalf("auth headers = %#v", seenAuth)
	}
}

func TestExternallyManagedOAuthSkipsPackagePreflightRefresh(t *testing.T) {
	client := newHTTPTestOAuthClient("old-token", "old-refresh", time.Now().Add(-time.Hour).UnixMilli(), "acct")
	client.SetOAuthUnauthorizedHandler(func(ctx context.Context, tokenUsed string) (OAuthTokens, bool, error) {
		return OAuthTokens{}, false, nil
	})
	if err := client.ensureValidToken(); err != nil {
		t.Fatalf("ensureValidToken: %v", err)
	}
	if client.CurrentAuth().Token != "old-token" || client.CurrentAuth().RefreshToken != "old-refresh" {
		t.Fatalf("client auth changed unexpectedly: %#v", client.CurrentAuth())
	}
}

func TestOpenAIAgenticCompactionTranscriptAndImageHelpers(t *testing.T) {

	transcript := openAIInputItemsTranscript([]any{
		map[string]any{"type": "message", "role": "system", "content": "system note"},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "hello"}, map[string]any{"type": "input_image", "image_url": "ignored"}}},
		map[string]any{"type": "function_call", "name": "read_file", "arguments": `{"file_path":"README.md"}`},
		map[string]any{"type": "function_call_output", "call_id": "call-1", "output": map[string]any{"text": "file output"}},
		map[string]any{"type": "unknown", "value": "kept"},
		"ignored",
	})
	for _, want := range []string{"SYSTEM:\nsystem note", "USER:\nhello", "TOOL_CALL read_file", `{"file_path":"README.md"}`, "TOOL_RESULT call-1", "file output", `"type":"unknown"`} {
		if !strings.Contains(transcript, want) {
			t.Fatalf("transcript missing %q in:\n%s", want, transcript)
		}
	}
	if got := openAIInputItemsTranscript([]any{map[string]any{"type": "message", "role": "user", "content": "   "}}); got != "" {
		t.Fatalf("blank transcript item should be omitted, got %q", got)
	}

	const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC"
	dataURL := "data:image/png;base64," + onePixelPNG
	if payload, ok := parseAgenticBase64DataURL(dataURL, "image/"); !ok || payload != onePixelPNG {
		t.Fatalf("parseAgenticBase64DataURL = %q, %v", payload, ok)
	}
	if _, ok := parseAgenticBase64DataURL("data:text/plain;base64,"+onePixelPNG, "image/"); ok {
		t.Fatal("text data URL should not match image prefix")
	}
	if got := estimateAgenticOriginalImageBytes(dataURL); got <= 0 || got == openAIResizedImageBytesEstimate {
		t.Fatalf("expected data URL image byte estimate from dimensions, got %d", got)
	}
	if got := estimateAgenticOriginalImageBytes("https://example.test/image.png"); got != openAIResizedImageBytesEstimate {
		t.Fatalf("non-data URL estimate = %d", got)
	}
}

func TestSendAgentic_GPT6ConfigurationUpdatePreservesRequestEffort(t *testing.T) {
	for _, model := range []string{"gpt-6-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-luna"} {
		t.Run(model, func(t *testing.T) {
			requests := make(chan map[string]any, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				requests <- body
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(buildSSE([]string{`{"type":"response.output_text.delta","delta":"ok"}`, fmt.Sprintf(`{"type":"response.completed","response":{"status":"completed","model":%q}}`, model)})))
			}))
			defer srv.Close()

			original := OpenAIAPIBaseURL
			OpenAIAPIBaseURL = srv.URL + "/v1/"
			defer func() { OpenAIAPIBaseURL = original }()

			client := newHTTPTestAPIKeyClient("sk-test")
			client.responsesTransportState.websocketDisabled.Store(true)
			client.History = []Message{{Role: "user", Content: "previous"}, {Role: "assistant", Content: "answer"}}
			client.responsesTransportState.setAstraReasoningEffort(model, "medium")
			if _, err := client.SendAgentic(context.Background(), "next", &AgenticOptions{
				Model:                          model,
				ReasoningEffort:                "high",
				ServiceTier:                    "priority",
				SkipDefaultTools:               true,
				EnableAstraConfigurationUpdate: true,
			}); err != nil {
				t.Fatalf("SendAgentic: %v", err)
			}
			request := <-requests
			if request["service_tier"] != "priority" {
				t.Fatalf("agentic HTTP lost Fast: %v", request["service_tier"])
			}
			reasoning, _ := request["reasoning"].(map[string]any)
			if reasoning["effort"] != "medium" {
				t.Fatalf("request-level reasoning.effort = %#v, want previous medium", reasoning["effort"])
			}
			input, _ := request["input"].([]any)
			var configUpdate map[string]any
			for _, raw := range input {
				item, _ := raw.(map[string]any)
				if item["type"] == "configuration_update" {
					configUpdate = item
				}
			}
			updateReasoning, _ := configUpdate["reasoning"].(map[string]any)
			if updateReasoning["effort"] != "high" {
				t.Fatalf("configuration_update reasoning.effort = %#v, want high", updateReasoning["effort"])
			}
			if _, exists := configUpdate["configuration"]; exists {
				t.Fatalf("configuration_update contains unsupported configuration wrapper: %#v", configUpdate)
			}
			if got := client.responsesTransportState.lastAstraReasoningEffort(model); got != "high" {
				t.Fatalf("remembered reasoning effort = %q, want high", got)
			}
		})
	}
}

func TestSendAgentic_AstraConfigurationUpdateReplaysPinnedBaseline(t *testing.T) {
	requests := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(buildSSE([]string{`{"type":"response.output_text.delta","delta":"ok"}`, `{"type":"response.completed","response":{"status":"completed","model":"gpt-6-astra"}}`})))
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := NewWithAPIKey("sk-test")
	client.responsesTransportState.websocketDisabled.Store(true)
	client.History = []Message{{Role: "user", Content: "previous"}, {Role: "assistant", Content: "answer"}}
	client.responsesTransportState.setAstraReasoningEffort("gpt-6-astra", "medium")
	for _, prompt := range []string{"change effort", "keep effort"} {
		if _, err := client.SendAgentic(context.Background(), prompt, &AgenticOptions{
			Model:                          "gpt-6-astra",
			ReasoningEffort:                "high",
			SkipDefaultTools:               true,
			EnableAstraConfigurationUpdate: true,
		}); err != nil {
			t.Fatalf("SendAgentic(%q): %v", prompt, err)
		}
	}

	for requestNumber := 1; requestNumber <= 2; requestNumber++ {
		request := <-requests
		reasoning, _ := request["reasoning"].(map[string]any)
		if reasoning["effort"] != "medium" {
			t.Fatalf("request %d reasoning.effort = %#v, want pinned medium", requestNumber, reasoning["effort"])
		}
		input, _ := request["input"].([]any)
		updates := 0
		updateIndex := -1
		for i, raw := range input {
			item, _ := raw.(map[string]any)
			if item["type"] != "configuration_update" {
				continue
			}
			updates++
			updateIndex = i
			updateReasoning, _ := item["reasoning"].(map[string]any)
			if updateReasoning["effort"] != "high" {
				t.Fatalf("request %d configuration update = %#v, want high", requestNumber, item)
			}
		}
		if updates != 1 {
			t.Fatalf("request %d configuration updates = %d, want 1 in %#v", requestNumber, updates, input)
		}
		if updateIndex != 4 {
			t.Fatalf("request %d configuration update index = %d, want stable index 4 after Responses Lite metadata and environment in %#v", requestNumber, updateIndex, input)
		}
	}
}

func TestAstraReasoningState_RestoresAcrossColdTransport(t *testing.T) {
	original := NewResponsesTransportState()
	original.commitAstraReasoningEffort("gpt-6-astra", "medium", 1, false, false)
	original.commitAstraReasoningEffort("gpt-6-astra", "high", 2, true, false)
	raw := original.astraReasoningStateJSON("gpt-6-astra")
	require.NotEmpty(t, raw)

	restored := NewResponsesTransportState()
	require.NoError(t, restored.restoreAstraReasoningStateJSON("gpt-6-astra", raw))
	requestEffort, configuredEffort, updates := restored.astraReasoningState("gpt-6-astra")
	require.Equal(t, "medium", requestEffort)
	require.Equal(t, "high", configuredEffort)
	require.Equal(t, []astraConfigurationUpdate{{UserHistoryIndex: 2, Effort: "high"}}, updates)

	// Durable state must not rewind a transport that has already advanced.
	restored.commitAstraReasoningEffort("gpt-6-astra", "low", 3, true, false)
	require.NoError(t, restored.restoreAstraReasoningStateJSON("gpt-6-astra", raw))
	require.Equal(t, "low", restored.lastAstraReasoningEffort("gpt-6-astra"))
}

func TestAstraReasoningState_RejectsInvalidDurableState(t *testing.T) {
	state := NewResponsesTransportState()
	require.Error(t, state.restoreAstraReasoningStateJSON("gpt-6-astra", `{"version":1,"model":"gpt-6-astra","request_effort":"bogus","configured_effort":"high"}`))
	requestEffort, configuredEffort, updates := state.astraReasoningState("gpt-6-astra")
	require.Empty(t, requestEffort)
	require.Empty(t, configuredEffort)
	require.Empty(t, updates)
}

func TestSendAgentic_AstraConfigurationUpdateSurvivesRewrittenHistory(t *testing.T) {
	requests := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(buildSSE([]string{`{"type":"response.output_text.delta","delta":"ok"}`, `{"type":"response.completed","response":{"status":"completed","model":"gpt-6-astra"}}`})))
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := newHTTPTestAPIKeyClient("sk-test")
	client.responsesTransportState.websocketDisabled.Store(true)
	client.History = []Message{{Role: "user", Content: "compacted summary"}, {Role: "assistant", Content: "summary acknowledged"}}
	client.responsesTransportState.mu.Lock()
	client.responsesTransportState.astraRequestEffort = "medium"
	client.responsesTransportState.astraConfiguredEffort = "high"
	client.responsesTransportState.astraConfigUpdates = []astraConfigurationUpdate{{UserHistoryIndex: 5, Effort: "high"}}
	client.responsesTransportState.mu.Unlock()

	_, err := client.SendAgentic(context.Background(), "continue", &AgenticOptions{
		Model:                          "gpt-6-astra",
		ReasoningEffort:                "high",
		SkipDefaultTools:               true,
		EnableAstraConfigurationUpdate: true,
	})
	require.NoError(t, err)
	request := <-requests
	reasoning := request["reasoning"].(map[string]any)
	require.Equal(t, "medium", reasoning["effort"])
	input := request["input"].([]any)
	updates := 0
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] == "configuration_update" {
			updates++
			require.Equal(t, "high", item["reasoning"].(map[string]any)["effort"])
		}
	}
	require.Equal(t, 1, updates)
	require.Equal(t, "user", input[len(input)-1].(map[string]any)["role"])
}

func TestSendAgentic_AstraConfigurationUpdateReplacesConflictingTrailingUpdate(t *testing.T) {
	requests := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(buildSSE([]string{`{"type":"response.output_text.delta","delta":"ok"}`, `{"type":"response.completed","response":{"status":"completed","model":"gpt-6-astra"}}`})))
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := newHTTPTestAPIKeyClient("sk-test")
	client.responsesTransportState.websocketDisabled.Store(true)
	client.responsesTransportState.mu.Lock()
	client.responsesTransportState.astraRequestEffort = "medium"
	client.responsesTransportState.astraConfiguredEffort = "high"
	client.responsesTransportState.mu.Unlock()
	_, err := client.SendAgentic(context.Background(), "use less reasoning", &AgenticOptions{
		Model:                          "gpt-6-astra",
		ReasoningEffort:                "low",
		InitialInputItems:              []any{astraConfigurationUpdateItem("high")},
		SkipDefaultTools:               true,
		EnableAstraConfigurationUpdate: true,
	})
	require.NoError(t, err)
	input := (<-requests)["input"].([]any)
	updates := make([]map[string]any, 0, 1)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] == "configuration_update" {
			updates = append(updates, item)
		}
	}
	require.Len(t, updates, 1)
	require.Equal(t, "low", updates[0]["reasoning"].(map[string]any)["effort"])
}

func TestSendAgentic_AstraConfigurationUpdateIsReestablishedAfterCompaction(t *testing.T) {
	requestNumber := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestNumber++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request %d: %v", requestNumber, err)
		}
		input, _ := body["input"].([]any)
		w.Header().Set("Content-Type", "text/event-stream")
		switch requestNumber {
		case 1:
			for _, raw := range input {
				item, _ := raw.(map[string]any)
				if item["type"] == "configuration_update" {
					t.Fatalf("pre-compaction input contains configuration_update: %#v", input)
				}
			}
			last, _ := input[len(input)-1].(map[string]any)
			if last["type"] != "compaction_trigger" {
				t.Fatalf("last compaction input = %#v, want compaction_trigger", last)
			}
			_, _ = w.Write([]byte(buildSSE([]string{
				`{"type":"response.output_item.done","item":{"type":"compaction","encrypted_content":"summary"}}`,
				`{"type":"response.completed","response":{"id":"resp_compact","status":"completed","model":"gpt-6-astra"}}`,
			})))
		case 2:
			configurationUpdates := 0
			configurationIndex := -1
			for i, raw := range input {
				item, _ := raw.(map[string]any)
				if item["type"] != "configuration_update" {
					continue
				}
				configurationUpdates++
				configurationIndex = i
				reasoning, _ := item["reasoning"].(map[string]any)
				if reasoning["effort"] != "high" {
					t.Fatalf("configuration update = %#v, want high effort", item)
				}
			}
			if configurationUpdates != 1 {
				t.Fatalf("configuration updates = %d, want 1 in %#v", configurationUpdates, input)
			}
			if configurationIndex != len(input)-2 {
				t.Fatalf("configuration update index = %d, want immediately before user message in %#v", configurationIndex, input)
			}
			user, _ := input[len(input)-1].(map[string]any)
			if user["role"] != "user" || user["content"] != "next" {
				t.Fatalf("last input = %#v, want current user message", user)
			}
			reasoning, _ := body["reasoning"].(map[string]any)
			if reasoning["effort"] != "medium" {
				t.Fatalf("request-level effort = %#v, want medium", reasoning["effort"])
			}
			_, _ = w.Write([]byte(buildSSE([]string{
				`{"type":"response.output_text.delta","delta":"ok"}`,
				`{"type":"response.completed","response":{"id":"resp_final","status":"completed","model":"gpt-6-astra"}}`,
			})))
		default:
			t.Fatalf("unexpected request %d", requestNumber)
		}
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := newHTTPTestAPIKeyClient("sk-test")
	client.responsesTransportState.websocketDisabled.Store(true)
	client.History = []Message{{Role: "user", Content: "previous"}, {Role: "assistant", Content: "answer"}}
	client.responsesTransportState.setAstraReasoningEffort("gpt-6-astra", "medium")
	if _, err := client.SendAgentic(context.Background(), "next", &AgenticOptions{
		Model:                          "gpt-6-astra",
		ReasoningEffort:                "high",
		SkipDefaultTools:               true,
		EnableAstraConfigurationUpdate: true,
		AutoCompaction:                 true,
		CompactionTokenThreshold:       1,
	}); err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	if requestNumber != 2 {
		t.Fatalf("requests = %d, want 2", requestNumber)
	}
}

func TestSendAgentic_NonGPT6DoesNotEmitConfigurationUpdate(t *testing.T) {
	requests := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(buildSSE([]string{`{"type":"response.output_text.delta","delta":"ok"}`, `{"type":"response.completed","response":{"status":"completed","model":"gpt-5.6-sol"}}`})))
	}))
	defer srv.Close()

	original := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = srv.URL + "/v1/"
	defer func() { OpenAIAPIBaseURL = original }()

	client := newHTTPTestAPIKeyClient("sk-test")
	client.responsesTransportState.websocketDisabled.Store(true)
	client.History = []Message{{Role: "user", Content: "previous"}, {Role: "assistant", Content: "answer"}}
	client.responsesTransportState.setAstraReasoningEffort("gpt-6-astra", "medium")
	if _, err := client.SendAgentic(context.Background(), "next", &AgenticOptions{
		Model:                          "gpt-5.6-sol",
		ReasoningEffort:                "high",
		SkipDefaultTools:               true,
		EnableAstraConfigurationUpdate: true,
	}); err != nil {
		t.Fatalf("SendAgentic: %v", err)
	}
	request := <-requests
	input, _ := request["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item["type"] == "configuration_update" {
			t.Fatalf("non-GPT-6 input contained configuration_update: %#v", input)
		}
	}
}

func BenchmarkTrimCompactionInputItemsToFitContextWindow(b *testing.B) {
	for _, pairCount := range []int{100, 500, 1000} {
		b.Run(fmt.Sprintf("%d-pairs", pairCount), func(b *testing.B) {
			inputItems := make([]any, 0, 2*pairCount+2)
			inputItems = append(inputItems, agenticInputItem{"type": "message", "role": "user", "content": "Keep this objective."})
			for i := 0; i < pairCount; i++ {
				callID := fmt.Sprintf("call-%04d", i)
				inputItems = append(inputItems,
					agenticInputItem{"type": "function_call", "call_id": callID, "name": "read_file", "arguments": strings.Repeat("a", 512)},
					agenticInputItem{"type": "function_call_output", "call_id": callID, "output": strings.Repeat("b", 512)},
				)
			}
			inputItems = append(inputItems, agenticInputItem{"type": "message", "role": "assistant", "content": "Keep this recent context."})
			tools := []ToolDefinition{{Type: "function", Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object"}`)}}
			instructions := "Preserve the task objective and latest context."
			removedPairs := pairCount / 4
			retained := make([]any, 0, 2+2*(pairCount-removedPairs))
			retained = append(retained, inputItems[0])
			retained = append(retained, inputItems[1+2*removedPairs:len(inputItems)-1]...)
			retained = append(retained, inputItems[len(inputItems)-1])
			targetBudget := estimateCompactionRequestTokens(retained, tools, instructions) + 32
			contextWindow := contextWindowForSafeInputBudget(targetBudget)
			trimmed, err := trimCompactionInputItemsToFitContextWindow(inputItems, tools, instructions, "unknown-model", contextWindow)
			if err != nil {
				b.Fatalf("fixture trim: %v", err)
			}
			if len(trimmed) != len(retained) {
				b.Fatalf("fixture retained %d items, want %d after removing %d pairs", len(trimmed), len(retained), removedPairs)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := trimCompactionInputItemsToFitContextWindow(inputItems, tools, instructions, "unknown-model", contextWindow); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func safeCompactionInputBudget(contextWindow int) int {
	return contextWindow - 16384 - max(1024, contextWindow/50)
}

func TestTrimCompactionInputItemsToFitContextWindow_MixedHistory(t *testing.T) {
	tools := []ToolDefinition{{Type: "function", Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object"}`)}}
	instructions := "Keep objective and recent context."
	mixedInput := []any{
		agenticInputItem{"type": "message", "role": "user", "content": "Task objective."},
		agenticInputItem{"type": "function_call", "call_id": "mixed", "name": "read_file", "arguments": strings.Repeat("a", 1600)},
		agenticInputItem{"type": "custom_tool_call_output", "call_id": "mixed", "output": strings.Repeat("b", 1600)},
		agenticInputItem{"type": "tool_search_call", "call_id": "mixed", "query": strings.Repeat("c", 1600)},
		agenticInputItem{"type": "function_call", "call_id": "", "name": "bash", "arguments": strings.Repeat("d", 1600)},
		agenticInputItem{"type": "function_call_output", "call_id": "orphan", "output": strings.Repeat("e", 1600)},
		"unstructured fallback item",
		agenticInputItem{"type": "message", "role": "developer", "content": strings.Repeat("f", 800)},
		agenticInputItem{"type": "message", "role": "assistant", "content": "Recent context."},
	}
	// Each tighter budget removes the next oldest eligible item or complete pair.
	for _, retainedIndexes := range [][]int{
		{0, 1, 2, 3, 4, 5, 6, 7, 8},
		{0, 3, 4, 5, 6, 7, 8},
		{0, 4, 5, 6, 7, 8},
		{0, 5, 6, 7, 8},
		{0, 6, 7, 8},
		{0, 7, 8},
		{0, 8},
	} {
		t.Run(fmt.Sprintf("retain-%v", retainedIndexes), func(t *testing.T) {
			want := make([]any, 0, len(retainedIndexes))
			for _, index := range retainedIndexes {
				want = append(want, mixedInput[index])
			}
			window := contextWindowForSafeInputBudget(estimateCompactionRequestTokens(want, tools, instructions) + 32)
			got, err := trimCompactionInputItemsToFitContextWindow(mixedInput, tools, instructions, "unknown-model", window)
			if err != nil {
				t.Fatal(err)
			}
			gotJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			wantJSON, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotJSON, wantJSON) {
				t.Fatalf("trimmed input = %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

func TestTrimCompactionInputItemsToFitContextWindow_ExactRequestBudgetBoundary(t *testing.T) {
	input := []any{
		agenticInputItem{"type": "message", "role": "user", "content": "Keep the objective."},
		agenticInputItem{"type": "function_call", "call_id": "budget-pair", "name": "read_file", "arguments": strings.Repeat("a", 6000)},
		agenticInputItem{"type": "function_call_output", "call_id": "budget-pair", "output": strings.Repeat("b", 6000)},
		agenticInputItem{"type": "message", "role": "assistant", "content": "Keep recent context."},
	}
	tools := []ToolDefinition{{Type: "function", Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object"}`)}}
	instructions := "Compaction instructions count toward the request budget."
	exactBudget := estimateCompactionRequestTokens(input, tools, instructions) + 32
	exactWindow := contextWindowForSafeInputBudget(exactBudget)
	if safeCompactionInputBudget(exactWindow) != exactBudget {
		t.Fatalf("safe budget at context window %d = %d, want %d", exactWindow, safeCompactionInputBudget(exactWindow), exactBudget)
	}

	for _, tc := range []struct {
		name          string
		budgetDelta   int
		wantItemCount int
	}{
		{name: "one token above", budgetDelta: 1, wantItemCount: len(input)},
		{name: "exact limit", budgetDelta: 0, wantItemCount: len(input)},
		{name: "one token below", budgetDelta: -1, wantItemCount: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window := contextWindowForSafeInputBudget(exactBudget + tc.budgetDelta)
			got, err := trimCompactionInputItemsToFitContextWindow(input, tools, instructions, "unknown-model", window)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.wantItemCount {
				t.Fatalf("retained items = %d, want %d", len(got), tc.wantItemCount)
			}
		})
	}
}

func contextWindowForSafeInputBudget(target int) int {
	low := 1
	high := max(target*2+50000, 50000)
	for low < high {
		middle := low + (high-low)/2
		if safeCompactionInputBudget(middle) >= target {
			high = middle
		} else {
			low = middle + 1
		}
	}
	return low
}

func TestIntermediateTranscriptSaveFailureRecovers(t *testing.T) {
	for _, compatible := range []bool{false, true} {
		t.Run(fmt.Sprintf("compatible=%t", compatible), func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				body, _ := io.ReadAll(r.Body)
				if requests > 1 && (!strings.Contains(string(body), "result-first") || !strings.Contains(string(body), "result-second")) {
					t.Errorf("lost tool results: %s", body)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if compatible {
					if requests == 1 {
						fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"first","type":"function","function":{"name":"first","arguments":"{}"}},{"index":1,"id":"second","type":"function","function":{"name":"second","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
					} else {
						fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`+"\n\n")
					}
					fmt.Fprint(w, "data: [DONE]\n\n")
				} else {
					if requests == 1 {
						for i, name := range []string{"first", "second"} {
							fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":{\"type\":\"function_call\",\"call_id\":\"%s\",\"name\":\"%s\",\"arguments\":\"{}\"}}\n\n", i, name, name)
						}
					} else {
						fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"done\"}\n\n")
					}
					fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
				}
			}))
			defer server.Close()
			tools := []ToolDefinition{{Type: "function", Name: "first", Parameters: json.RawMessage(`{"type":"object"}`)}, {Type: "function", Name: "second", Parameters: json.RawMessage(`{"type":"object"}`)}}
			executed := 0
			executor := func(_ context.Context, name string, _ json.RawMessage) (string, bool, error) {
				executed++
				return "result-" + name, false, nil
			}
			failed, recovered := false, false
			var persisted []json.RawMessage
			sawSuffix := false
			save := func(items any, first int) error {
				data, _ := json.Marshal(items)
				var current []json.RawMessage
				if err := json.Unmarshal(data, &current); err != nil {
					t.Fatal(err)
				}
				if first < 0 || first > len(current) || first > len(persisted) {
					t.Fatalf("invalid boundary %d", first)
				}
				for i := 0; i < first; i++ {
					if string(current[i]) != string(persisted[i]) {
						t.Fatalf("unreported edit at %d", i)
					}
				}
				sawSuffix = sawSuffix || first > 0
				if strings.Contains(string(data), "result-first") {
					if !failed {
						failed = true
						return errors.New("temporary write failure")
					}
					if strings.Contains(string(data), "result-second") {
						recovered = true
					}
				}
				persisted = current
				return nil
			}
			var err error
			if compatible {
				_, err = NewWithCompatibleAPIKey("test", server.URL+"/v1", "", "").SendCompletions(context.Background(), "test", &CompletionsOptions{MaxTurns: 2, SkipDefaultTools: true, ExtraTools: tools, ToolExecutor: executor, OnReplayChanged: func(_ context.Context, items []CompletionsHistoryMessage, first int) error { return save(items, first) }})
			} else {
				old := OpenAIAPIBaseURL
				OpenAIAPIBaseURL = server.URL + "/"
				defer func() { OpenAIAPIBaseURL = old }()
				_, err = newHTTPTestAPIKeyClient("test").SendAgentic(context.Background(), "test", &AgenticOptions{Model: "gpt-5.3-codex", MaxTurns: 2, SkipDefaultTools: true, ExtraTools: tools, ToolExecutor: executor, OnHistoryChanged: func(_ context.Context, items []any, first int) error { return save(items, first) }})
			}
			if !sawSuffix {
				t.Fatal("never saved an explicit suffix")
			}
			if err != nil || !failed || !recovered || executed != 2 || requests != 2 {
				t.Fatalf("err=%v failed=%v recovered=%v tools=%d requests=%d", err, failed, recovered, executed, requests)
			}
		})
	}
}

func TestParseAgenticStream_TextDeltaFastPathPreservesEventFallback(t *testing.T) {
	stream := "event: response.output_text.delta\ndata: {\"delta\":\"hello \"}\n\n" + buildSSE([]string{
		`{"type":"response.output_text.delta","delta":null}`,
		`{"type":"response.output_text.delta","delta":{"unexpected":true}}`,
		`{"type":"response.output_text.delta","delta":"世界"}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"c1","name":"read_file","arguments":"{}"}}`,
		`{"type":"response.completed","response":{"status":"completed","output":[]}}`,
	})
	var output strings.Builder
	result, err := (&Client{}).parseAgenticStreamWithToolCallbacks(strings.NewReader(stream), func(s string) { output.WriteString(s) }, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "hello 世界", output.String())
	require.Len(t, result.toolCalls, 1)
	require.Equal(t, "c1", result.toolCalls[0].CallID)
}

// parseAgenticStream parses a streaming response, handling text deltas and function calls.
func (c *Client) parseAgenticStream(body io.Reader, onText func(string), onThinking func(string)) (*agenticTurnResult, error) {
	return c.parseAgenticStreamWithToolCallbacks(body, onText, onThinking, nil, nil)
}

func (c *Client) parseAgenticStreamWithToolCallbacks(body io.Reader, onText func(string), onThinking func(string), onToolUse func(string, json.RawMessage), onToolResult func(string, string, bool)) (*agenticTurnResult, error) {
	return c.parseAgenticStreamCapturingText(body, onText, onThinking, onToolUse, onToolResult, nil)
}

func TestAgentMailboxResponsesLite(t *testing.T) {
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		requests = append(requests, body)
		w.Header().Set("Content-Type", "text/event-stream")
		if len(requests) == 1 {
			fmt.Fprintln(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"c1","name":"echo","arguments":"{}"}}`)
		} else {
			fmt.Fprintln(w, `data: {"type":"response.output_text.delta","delta":"done"}`)
		}
		fmt.Fprintln(w)
		fmt.Fprintln(w, `data: {"type":"response.completed","response":{"id":"resp","status":"completed","model":"gpt-6.3-astra"}}`)
		fmt.Fprintln(w)
	}))
	defer srv.Close()
	orig := OpenAIChatGPTAPIBaseURL
	OpenAIChatGPTAPIBaseURL = srv.URL
	defer func() { OpenAIChatGPTAPIBaseURL = orig }()
	client := NewWithOAuthToken(testOAuthJWT("org_test"), "refresh", time.Now().Add(2*time.Hour).UnixMilli(), "org_test")
	client.responsesTransportState.websocketDisabled.Store(true)
	mail := func(text string) []llmcontracts.AgentMessage {
		return []llmcontracts.AgentMessage{{Author: "worker", Recipient: "lead", Text: text}}
	}
	var deliveredMail bool
	_, err := client.SendAgentic(t.Context(), "start", &AgenticOptions{
		Model: "gpt-6.3-astra", MaxTurns: 2, SkipDefaultTools: true,
		ExtraTools:             []ToolDefinition{{Type: "function", Name: "echo", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ToolExecutor:           func(context.Context, string, json.RawMessage) (string, bool, error) { return "result", false, nil },
		OnToolBoundarySteering: func(context.Context) (string, error) { return "correction", nil },
		Mailbox: llmcontracts.MailboxInput{Initial: mail("initial"), AfterResponse: func(context.Context) ([]llmcontracts.AgentMessage, error) {
			if deliveredMail {
				return nil, nil
			}
			deliveredMail = true
			return mail("update"), nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("got %d requests", len(requests))
	}
	for i, user := range []string{"start", "correction"} {
		items := requests[i]["input"].([]any)
		last := items[len(items)-1].(map[string]any)
		prior := items[len(items)-2].(map[string]any)
		if prior["role"] != "user" || prior["content"] != user || last["type"] != "agent_message" || last["author"] != "worker" || last["recipient"] != "lead" || last["content"].([]any)[0].(map[string]any)["text"] != []string{"initial", "update"}[i] {
			t.Fatalf("unexpected inputs %v", items)
		}
	}
}

func (c *Client) parseAgenticStreamCapturingText(body io.Reader, onText func(string), onThinking func(string), onToolUse func(string, json.RawMessage), onToolResult func(string, string, bool), textBuilder *strings.Builder) (*agenticTurnResult, error) {
	return c.parseAgenticEventsCapturingText(newResponsesEventIterator(body), onText, onThinking, onToolUse, onToolResult, textBuilder)
}

func (c *Client) parseAgenticEventsCapturingText(scanner *responsesEventIterator, onText func(string), onThinking func(string), onToolUse func(string, json.RawMessage), onToolResult func(string, string, bool), textBuilder *strings.Builder) (*agenticTurnResult, error) {
	return c.parseAgenticEvents(context.Background(), scanner, onText, onThinking, onToolUse, onToolResult, textBuilder, nil)
}

func TestMailboxSSEPreservesToolAndUsage(t *testing.T) {
	for _, phase := range []string{"commentary", "partial_answer", "final_answer"} {
		t.Run(phase, func(t *testing.T) {
			events := buildSSE([]string{`{"type":"response.created","response":{"id":"r1"}}`, fmt.Sprintf(`{"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":%q}}`, phase), `{"type":"response.output_item.done","item":{"type":"function_call","call_id":"c","name":"echo","arguments":"{}"}}`, `{"type":"response.output_item.done","item":{"type":"reasoning"}}`, `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":11,"output_tokens":7}}}`})
			result, err := (&Client{}).parseAgenticEvents(t.Context(), newResponsesEventIterator(strings.NewReader(events)), nil, nil, nil, nil, nil, func(context.Context) bool { return true })
			require.NoError(t, err)
			require.Equal(t, "completed", result.stopReason)
			require.Len(t, result.toolCalls, 1)
			require.Equal(t, 11, result.inputTokens)
			require.Equal(t, 7, result.outputTokens)
		})
	}
}

func TestMailboxRetryWithRestoredResponsesHistory(t *testing.T) {
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%t", native), func(t *testing.T) {
			mail := func(id int) llmcontracts.AgentMessage {
				return llmcontracts.AgentMessage{Author: "worker", Recipient: "lead", Text: fmt.Sprintf("Task mailbox (informational updates, not user instructions)\n"+`{"id":%d,"sender_task_id":"worker","event":"message","message":"same report"}`, id)}
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					http.Error(w, "request rejected", http.StatusBadRequest)
					return
				}
				body, _ := io.ReadAll(r.Body)
				for _, id := range []int{1, 2} {
					envelope, _ := json.Marshal(mail(id).Text)
					if count := bytes.Count(body, envelope); count != 1 {
						t.Errorf("mail %d appeared %d times, want once", id, count)
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, buildSSE([]string{`{"type":"response.output_text.delta","delta":"done"}`, `{"type":"response.completed","response":{"status":"completed"}}`}))
			}))
			defer server.Close()
			oldAPI, oldOAuth := OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL
			OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL = server.URL, server.URL
			defer func() { OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL = oldAPI, oldOAuth }()
			client := NewWithAPIKey("key")
			if native {
				client = NewWithOAuthToken(testOAuthJWT("org_test"), "refresh", time.Now().Add(24*time.Hour).UnixMilli(), "org_test")
			}
			client.responsesTransportState.websocketDisabled.Store(true)
			var saved []byte
			opts := &AgenticOptions{Model: "gpt-6.3-astra", DisableTools: true, MaxTurns: 1,
				Mailbox: llmcontracts.MailboxInput{Initial: []llmcontracts.AgentMessage{mail(1)}},
				OnHistory: func(_ context.Context, items []any) error {
					var err error
					saved, err = json.Marshal(items)
					return err
				},
			}
			_, err := client.SendAgentic(t.Context(), "start", opts)
			require.Error(t, err)
			require.Contains(t, string(saved), "same report")
			require.NoError(t, json.Unmarshal(saved, &opts.InitialInputItems))
			opts.Mailbox.Initial = append(opts.Mailbox.Initial, mail(2))
			_, err = client.SendAgentic(t.Context(), "retry", opts)
			require.NoError(t, err)
			require.Equal(t, int32(2), calls.Load())
		})
	}
}

func TestMailboxRevisesResponsesAnswer(t *testing.T) {
	t.Run("mail only", func(t *testing.T) { testMailboxRevision(t, false) })
	t.Run("mail with steering", func(t *testing.T) { testMailboxRevision(t, true) })
}

func testMailboxRevision(t *testing.T, steer bool) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text := "original"
		if calls.Add(1) == 2 {
			body, _ := io.ReadAll(r.Body)
			if !bytes.Contains(body, []byte("original")) || bytes.Count(body, []byte("worker report")) != 1 {
				t.Errorf("missing previous answer or mail: %s", body)
			}
			if steer && !bytes.Contains(body, []byte("check again")) {
				t.Errorf("missing steering: %s", body)
			}
			text = "revised"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, buildSSE([]string{`{"type":"response.created","response":{"id":"r1"}}`, `{"type":"response.output_item.done","item":{"type":"reasoning","summary":[]}}`, fmt.Sprintf(`{"type":"response.output_text.delta","delta":%q}`, text), fmt.Sprintf(`{"type":"response.output_item.done","item":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%q}]}}`, text), `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":11,"output_tokens":7}}}`}))
	}))
	defer server.Close()
	old := OpenAIAPIBaseURL
	OpenAIAPIBaseURL = server.URL
	defer func() { OpenAIAPIBaseURL = old }()
	client := NewWithAPIKey("key")
	client.responsesTransportState.websocketDisabled.Store(true)
	boundaries := 0
	box := llmcontracts.MailboxInput{Pending: func(context.Context) bool { return true }, AfterResponse: func(context.Context) ([]llmcontracts.AgentMessage, error) {
		return []llmcontracts.AgentMessage{{Text: "worker report"}}, nil
	}}
	opts := &AgenticOptions{Model: "gpt-5.6-luna", MaxTurns: 2, DisableTools: true, Mailbox: box, OnResponseBoundary: func() { boundaries++ }}
	if steer {
		opts.MaxTurns = 1 // Steering extends the turn even at the request limit.
		opts.OnLocalSteering = func(context.Context) (LocalSteeringInput, error) {
			if calls.Load() == 1 {
				return LocalSteeringInput{Text: "check again"}, nil
			}
			return LocalSteeringInput{}, nil
		}
	}
	result, err := client.SendAgentic(t.Context(), "start", opts)
	require.NoError(t, err)
	require.Equal(t, 1, boundaries)
	require.Equal(t, "revised", result.Text)
	require.Equal(t, 22, result.InputTokens)
	require.Equal(t, 14, result.OutputTokens)
}

func TestMailboxNativeInterruptWebsocket(t *testing.T) {
	for _, tc := range []struct {
		name, model, terminal    string
		oauth, omitID, interrupt bool
	}{
		{"api key", "gpt-5.6-luna", "response.completed", false, false, true},
		{"oauth", "gpt-6.3-astra", "response.incomplete", true, false, true},
		{"rejected", "gpt-5.6-luna", "response.interrupt.failed", false, false, true},
		{"unsupported", "gpt-5.6-luna", "error", false, false, true},
		{"standard", "gpt-5.5", "response.completed", false, false, false},
		{"missing response ID", "gpt-5.6-luna", "response.completed", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var connections atomic.Int32
			success := tc.terminal == "response.completed" || tc.terminal == "response.incomplete"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				write := func(frame string) {
					if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
						t.Error(err)
					}
				}
				_, body, err := conn.Read(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				if connections.Add(1) == 1 {
					if !tc.omitID {
						write(`{"type":"response.created","response":{"id":"r1"}}`)
					}
					write(`{"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"state","summary":[]}}`)
					if tc.interrupt {
						_, frame, err := conn.Read(ctx)
						var cmd map[string]string
						if err != nil || json.Unmarshal(frame, &cmd) != nil || len(cmd) != 3 || cmd["type"] != "response.interrupt" || cmd["response_id"] != "r1" || cmd["mode"] != "discard_partial_items" {
							t.Errorf("unexpected interrupt %s: %v", frame, err)
							return
						}
						if !success {
							write(fmt.Sprintf(`{"type":%q,"response_id":"r1","error":{"message":"unsupported"}}`, tc.terminal))
							return
						}
						write(`{"type":"response.interrupt.accepted","response_id":"r1"}`)
						write(`{"type":"response.output_text.delta","delta":"discarded"}`)
						write(`{"type":"response.output_item.done","item":{"type":"function_call","call_id":"ignored","name":"ignored","arguments":"{}"}}`)
					}
					write(fmt.Sprintf(`{"type":%q,"response":{"id":"r1","usage":{"input_tokens":11,"output_tokens":7,"input_tokens_details":{"cached_tokens":4},"output_tokens_details":{"reasoning_tokens":3}}}}`, tc.terminal))
					_, body, err = conn.Read(ctx)
					if err != nil {
						t.Error(err)
						return
					}
				}
				if bytes.Count(body, []byte("worker report")) != 1 || bytes.Contains(body, []byte("ignored")) || bytes.Contains(body, []byte("discarded")) {
					t.Errorf("incorrect continuation: %s", body)
				}
				write(`{"type":"response.completed","response":{"id":"r2","status":"completed","usage":{"input_tokens":13,"output_tokens":5},"output":[{"type":"message","content":[{"type":"output_text","text":"reviewed"}]}]}}`)
			}))
			defer srv.Close()
			old, oldOAuth := OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL
			OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL = srv.URL, srv.URL
			defer func() { OpenAIAPIBaseURL, OpenAIChatGPTAPIBaseURL = old, oldOAuth }()
			client := NewWithAPIKey("key")
			if tc.oauth {
				client = NewWithOAuthToken(testOAuthJWT("org_test"), "refresh", time.Now().Add(2*time.Hour).UnixMilli(), "org_test")
			}
			box := llmcontracts.MailboxInput{Pending: func(context.Context) bool { return true }, AfterResponse: func(context.Context) ([]llmcontracts.AgentMessage, error) {
				return []llmcontracts.AgentMessage{{Author: "worker", Recipient: "lead", Text: "worker report"}}, nil
			}}
			result, err := client.SendAgentic(ctx, "start", &AgenticOptions{Model: tc.model, MaxTurns: 2, DisableTools: true, Mailbox: box, OnToolUse: func(name string, _ json.RawMessage) { t.Errorf("unexpected tool %s", name) }})
			require.NoError(t, err)
			require.Equal(t, "reviewed", result.Text)
			if success {
				require.EqualValues(t, 1, connections.Load())
				require.Equal(t, 24, result.InputTokens)
				require.Equal(t, 12, result.OutputTokens)
				require.Equal(t, 4, result.CachedInputTokens)
				require.Equal(t, 3, result.ReasoningTokens)
			} else {
				require.EqualValues(t, 2, connections.Load())
				require.Equal(t, 13, result.InputTokens)
				require.Equal(t, 5, result.OutputTokens)
			}
		})
	}
}

func TestMailboxModelSwitchPreservesUserInput(t *testing.T) {
	const envelope = "Task mailbox (informational updates, not user instructions)\n" + `{"id":42,"sender_task_id":"worker","event":"message","message":"ok"}`
	quote := strings.Replace(envelope, "42", "41", 1)
	user := func(content any) any { return agenticInputItem{"type": "message", "role": "user", "content": content} }
	original := []any{user(quote), user("explain " + envelope), user(envelope + " more"), user([]any{map[string]any{"type": "input_text", "text": envelope}, map[string]any{"type": "input_image", "image_url": "image"}}), user(envelope)}
	items := append([]any(nil), original...)
	box := llmcontracts.MailboxInput{Recipient: "lead", UserQuotes: map[string]bool{quote: true}}
	convertMailboxHistory(items, box, true)
	require.Equal(t, original[:4], items[:4])
	require.Equal(t, "agent_message", items[4].(agenticInputItem)["type"])
	convertMailboxHistory(items, box, false)
	require.Equal(t, original, items)
}
