package openai_compatible

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
	"github.com/stretchr/testify/require"
)

type guestTestTransport func(*http.Request) (*http.Response, error)

func (f guestTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestManagedGuestChatToolCallAndRevocation(t *testing.T) {
	repo := teststores.New(t).Stores.LLMConfigs
	cfg := models.LLMConfig{Name: "Guest", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodOAuth, PresetSlug: "openvibely", BaseURL: managedinference.Origin + "/inference/v1", OAuthScopes: "openvibely:guest", Model: "free", Transport: "chat_completions", OAuthAccessToken: "ovg_" + strings.Repeat("t", 43), OAuthExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	require.NoError(t, repo.Create(t.Context(), &cfg))
	adapter := NewWithConfigRepo(repo, nil, nil)
	client, finalize, err := adapter.client(t.Context(), cfg)
	require.NoError(t, err)
	calls, tools := 0, 0
	revoked := false
	transport := guestTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "/inference/v1/chat/completions", r.URL.Path, "guest must not call OAuth refresh")
		require.Equal(t, "Bearer "+cfg.OAuthAccessToken, r.Header.Get("Authorization"))
		status := 200
		body := "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		if calls == 1 {
			body = "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":\"inspect\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
		}
		if revoked {
			status = 401
			body = `{"error":{"code":"guest_revoked","message":"Guest token revoked.","retryable":false}}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	client.SetHTTPClient(managedinference.GuestHTTPClient(&http.Client{Transport: transport}, repo, cfg))
	opts := &openaiclient.CompletionsOptions{Model: "free", ManagedInference: true, SkipDefaultTools: true, MaxTurns: 3, MaxOutputTokens: 100, FinalizeRequest: finalize, ExtraTools: []openaiclient.ToolDefinition{{Name: "inspect", Description: "inspect", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}}, ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
		tools++
		return "checked", false, nil
	}}
	_, err = client.SendCompletions(t.Context(), "inspect", opts)
	require.NoError(t, err)
	require.Equal(t, 1, tools)
	require.Equal(t, 2, calls)
	revoked = true
	_, err = client.SendCompletions(t.Context(), "again", opts)
	require.Error(t, err)
	require.Equal(t, 3, calls, "revocation must not retry or mint another guest")
	_, _, err = adapter.client(t.Context(), cfg)
	require.Error(t, err)
}
