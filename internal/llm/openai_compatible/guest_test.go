package openai_compatible

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
	"github.com/stretchr/testify/assert"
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

func TestManagedGuestUpgradeRefreshesExistingModel(t *testing.T) {
	ctx := t.Context()
	repo := teststores.New(t).Stores.LLMConfigs
	guest := &models.LLMConfig{Name: "Guest owner", Model: "pending-discovery", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodOAuth, PresetSlug: "openvibely", BaseURL: managedinference.Origin + "/inference/v1", OAuthScopes: "openvibely:guest"}
	require.NoError(t, repo.Create(ctx, guest))
	p, err := repo.AttachProviderConnection(ctx, guest.ID, "OpenVibely")
	require.NoError(t, err)
	tools := true
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "free", Visible: true, IsFree: true, SupportsTools: &tools}}, "live"))
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	var modelID string
	for _, option := range options {
		if option.ProviderConnectionID == p.ID && option.Model == "free" {
			modelID = option.ID
		}
	}
	require.NotEmpty(t, modelID)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.NoError(t, r.ParseForm())
		assert.Equal(t, "openvibely", r.PostForm.Get("client_id"))
		assert.Equal(t, "refresh_token", r.PostForm.Get("grant_type"))
		assert.Equal(t, "account-refresh", r.PostForm.Get("refresh_token"))
		if r.PostForm.Get("client_id") != "openvibely" {
			http.Error(w, `{"error":"invalid_client"}`, 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"access_token":"renewed-account","refresh_token":"renewed-refresh","expires_in":900,"token_type":"Bearer"}`)
	}))
	defer server.Close()
	anchor, err := repo.GetByID(ctx, p.ConfigID)
	require.NoError(t, err)
	fingerprint := anchor.DiscoveryFingerprint()
	anchor.OAuthScopes = "inference"
	anchor.OAuthClientID = "openvibely"
	anchor.OAuthAuthorizeURL = managedinference.Origin + "/oauth/authorize"
	anchor.OAuthTokenURL = server.URL
	anchor.OAuthAccessToken = "expired-account"
	anchor.OAuthRefreshToken = "account-refresh"
	anchor.OAuthExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
	anchor.CustomAuthConfigJSON = llmcustomauth.MarshalConfig(llmcustomauth.Config{Enabled: true, StandardTokenFields: true, RefreshURL: server.URL, RefreshRequestFormat: "form", RefreshIncludeClient: true, RefreshIncludeGrantType: true, AllowPrivateEndpoints: true})
	require.NoError(t, repo.SaveProviderSettings(ctx, p.ID, p.Name, anchor, nil, "", fingerprint))
	existing, err := repo.GetByID(ctx, modelID)
	require.NoError(t, err)
	require.False(t, existing.IsManagedGuest())
	require.NotEmpty(t, existing.OAuthConnectionID)
	adapter := NewWithConfigRepo(repo, nil, nil)
	refreshed, err := adapter.ensureFreshOAuth(ctx, *existing, false, "")
	require.NoError(t, err)
	require.Equal(t, "renewed-account", refreshed.OAuthAccessToken)
	require.Equal(t, 1, calls)
	saved, err := repo.GetByID(ctx, p.ConfigID)
	require.NoError(t, err)
	require.Equal(t, "renewed-account", saved.OAuthAccessToken)
}
