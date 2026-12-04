package openaiclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type managedTestTransport func(*http.Request) (*http.Response, error)

func (fn managedTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestManagedInferenceRetryKeepsRequestKey(t *testing.T) {
	client := NewWithCompatibleAPIKey("token", "https://openvibely.ai/inference/v1", "Authorization", "Bearer ")
	calls := 0
	client.SetHTTPClient(&http.Client{Transport: managedTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Idempotency-Key") != "same-turn" {
			t.Fatal("changed request key")
		}
		if calls == 1 {
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"0"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"key_parallel_cap_hit","retryable":true}}`))}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("done"))}, nil
	})})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.doCompletionsRequest(ctx, "https://openvibely.ai/inference/v1/chat/completions", func() (*http.Request, error) {
		r, err := http.NewRequestWithContext(ctx, "POST", "https://openvibely.ai/inference/v1/chat/completions", strings.NewReader("{}"))
		r.Header.Set("Idempotency-Key", "same-turn")
		return r, err
	}, &CompletionsOptions{ManagedInference: true})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || calls != 2 {
		t.Fatalf("status %d calls %d", resp.StatusCode, calls)
	}
}
func TestManagedInferenceNoCreditReturnsError(t *testing.T) {
	client := NewWithCompatibleAPIKey("token", "https://openvibely.ai/inference/v1", "Authorization", "Bearer ")
	calls := 0
	client.SetHTTPClient(&http.Client{Transport: managedTestTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 402, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"insufficient_allowance","message":"Available balance is below the request reservation.","retryable":false}}`))}, nil
	})})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := client.SendCompletions(ctx, "1+1=", &CompletionsOptions{Model: "test", ManagedInference: true, SkipDefaultTools: true, MaxTurns: 1, MaxOutputTokens: 100})
	if err == nil || !strings.Contains(err.Error(), "insufficient_allowance") || calls != 1 || ctx.Err() != nil {
		t.Fatalf("calls=%d err=%v context=%v", calls, err, ctx.Err())
	}
}

func TestManagedInferenceCreditFailureStopsAfterCompletedTool(t *testing.T) {
	client := NewWithCompatibleAPIKey("token", "https://openvibely.ai/inference/v1", "Authorization", "Bearer ")
	keys := []string{}
	client.SetHTTPClient(&http.Client{Transport: managedTestTransport(func(r *http.Request) (*http.Response, error) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		status := 200
		if len(keys) == 1 {
			body = "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"inspect\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
		}
		if len(keys) == 2 {
			status = 402
			body = `{"error":{"code":"insufficient_allowance"}}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	tools := 0
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := client.SendCompletions(ctx, "inspect", &CompletionsOptions{
		Model: "test", ManagedInference: true, SkipDefaultTools: true, MaxTurns: 3, MaxOutputTokens: 100,
		ExtraTools: []ToolDefinition{{Name: "inspect", Description: "inspect", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}},
		ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
			tools++
			return "checked", false, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "insufficient_allowance") || ctx.Err() != nil {
		t.Fatalf("err=%v context=%v", err, ctx.Err())
	}
	if tools != 1 || len(keys) != 2 || keys[0] == "" || keys[0] == keys[1] {
		t.Fatalf("tools=%d keys=%v", tools, keys)
	}
}
