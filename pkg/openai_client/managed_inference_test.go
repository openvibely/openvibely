package openaiclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/httpretry"
	"github.com/stretchr/testify/require"
)

type managedTestTransport func(*http.Request) (*http.Response, error)

func (fn managedTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestManagedInferenceRetriesWithoutIdempotencyKey(t *testing.T) {
	for _, tt := range []struct {
		name       string
		status     int
		body       string
		retryAfter string
		minDelay   time.Duration
	}{
		{
			name: "model busy", status: http.StatusTooManyRequests,
			body:       `{"error":{"code":"key_parallel_cap_hit","retryable":true}}`,
			retryAfter: "2", minDelay: 2 * time.Second,
		},
		{
			name: "interrupted stream", status: http.StatusOK,
			body: "data: {\"choices\":[{\"delta\":{\"content\":\"partial answer\"}}]}\n\n",
		},
		{
			name: "service unavailable", status: http.StatusServiceUnavailable,
			body: `{"error":{"code":"pricing_unavailable","retryable":true}}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var delays []time.Duration
			ctx := httpretry.WithRetryTimer(t.Context(), func(delay time.Duration) <-chan time.Time {
				delays = append(delays, delay)
				return time.After(0)
			})
			client := NewWithCompatibleAPIKey("token", "https://openvibely.ai/inference/v1", "Authorization", "Bearer ")
			calls := 0
			client.SetHTTPClient(&http.Client{Transport: managedTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				require.NotContains(t, r.Header, http.CanonicalHeaderKey("Idempotency-Key"))
				header := make(http.Header)
				if calls == 1 {
					if tt.status != http.StatusServiceUnavailable {
						header.Set("X-OV-Request-ID", "first-attempt")
					}
					if tt.retryAfter != "" {
						header.Set("Retry-After", tt.retryAfter)
					}
					return &http.Response{StatusCode: tt.status, Header: header, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
				}
				body := "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
				header.Set("X-OV-Request-ID", "second-attempt")
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
			})})
			result, err := client.SendCompletions(ctx, "hello", &CompletionsOptions{
				Model: "beam-contributor", ManagedInference: true, SkipDefaultTools: true, MaxTurns: 1,
			})
			require.NoError(t, err)
			require.Equal(t, "hello", result.Text)
			require.Equal(t, 2, calls)
			require.Len(t, delays, 1)
			require.GreaterOrEqual(t, delays[0], tt.minDelay)
		})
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
	calls := 0
	client.SetHTTPClient(&http.Client{Transport: managedTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.NotContains(t, r.Header, http.CanonicalHeaderKey("Idempotency-Key"))
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		status := 200
		if calls == 1 {
			body = "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"inspect\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
		}
		if calls == 2 {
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
	require.Equal(t, 1, tools)
	require.Equal(t, 2, calls)
}
