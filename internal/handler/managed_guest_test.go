package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func TestManagedGuestSignInPreservesAccessUntilSave(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	t.Setenv("OAUTH_REDIRECT_MODE", "localhost_manual")
	h, e, repo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	guest := &models.LLMConfig{Name: "Free guest", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth, OAuthScopes: "openvibely:guest", BaseURL: managedinference.Origin + "/inference/v1", ModelsURL: managedinference.Origin + "/inference/v1/models", Transport: "chat_completions", Model: "free", IsDefault: true, OAuthAccessToken: "ovg_" + strings.Repeat("g", 43), OAuthExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	p, err := repo.CreateProviderConnection(ctx, guest, "OpenVibely")
	require.NoError(t, err)
	tools := true
	catalog := []models.DiscoveredModel{{ID: "free", Visible: true, IsFree: true, SupportsTools: &tools}, {ID: "second", Visible: true, IsFree: true, SupportsTools: &tools}}
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, catalog, "live"))
	h.providerCatalogFetch = func(_ context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
		require.False(t, cfg.IsManagedGuest())
		require.Equal(t, "signed-in-access", cfg.OAuthAccessToken)
		return catalog, nil
	}
	start := func() string {
		form := url.Values{"provider_connection_id": {p.ID}, "auth_method": {"oauth"}}
		req := httptest.NewRequest("POST", "/models/oauth/setup", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		var flow struct {
			SessionID string `json:"session_id"`
			URL       string `json:"authorization_url"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &flow))
		require.Contains(t, flow.URL, "https://openvibely.ai/oauth/authorize")
		before, err := repo.GetByID(ctx, guest.ID)
		require.NoError(t, err)
		require.True(t, before.IsManagedGuest())
		require.Equal(t, guest.OAuthAccessToken, before.OAuthAccessToken)
		return flow.SessionID
	}
	canceled := start()
	req := httptest.NewRequest("DELETE", "/models/oauth/setup", nil)
	req.Header.Set(modelOAuthSetupHeader, canceled)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Less(t, rec.Code, 300, rec.Body.String())
	unchanged, err := repo.GetByID(ctx, guest.ID)
	require.NoError(t, err)
	require.True(t, unchanged.IsManagedGuest())
	require.Equal(t, guest.OAuthAccessToken, unchanged.OAuthAccessToken)
	session := start()
	t.Cleanup(func() { removeModelOAuthSetup(session) })
	require.NoError(t, h.finishModelOAuthSetup(session, "signed-in-access", "signed-in-refresh", time.Now().Add(time.Hour).UnixMilli(), "", "real-account"))
	// Completing browser authentication alone still leaves the saved guest intact.
	unchanged, err = repo.GetByID(ctx, guest.ID)
	require.NoError(t, err)
	require.True(t, unchanged.IsManagedGuest())
	form := url.Values{"name": {"OpenVibely"}, "oauth_setup_session": {session}, "oauth_connection_id": {""}}
	req = httptest.NewRequest("POST", "/providers/"+p.ID+"/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	all, err := repo.List(ctx)
	require.NoError(t, err)
	connection := ""
	for _, cfg := range all {
		if cfg.ProviderConnectionID != p.ID {
			continue
		}
		require.False(t, cfg.IsManagedGuest())
		require.Equal(t, "signed-in-access", cfg.OAuthAccessToken)
		require.NotEmpty(t, cfg.OAuthConnectionID)
		if connection == "" {
			connection = cfg.OAuthConnectionID
		}
		require.Equal(t, connection, cfg.OAuthConnectionID)
	}
	selected, err := repo.GetDefault(ctx)
	require.NoError(t, err)
	require.Equal(t, guest.ID, selected.ID)
	provider, err := repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	require.False(t, provider.Guest)
}

func TestManagedGuestUsageHasNoBalanceRequest(t *testing.T) {
	h, _, repo := setupTestHandler(t)
	cfg := &models.LLMConfig{Name: "Guest", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth, OAuthScopes: "openvibely:guest", BaseURL: managedinference.Origin + "/inference/v1", Model: "free"}
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	p, err := repo.CreateProviderConnection(ctx, cfg, "OpenVibely")
	require.NoError(t, err)
	cfg, err = repo.GetByID(ctx, cfg.ID)
	require.NoError(t, err)
	usage, err := h.managedAccountUsage(ctx, *cfg)
	require.NoError(t, err)
	require.True(t, usage.Guest)
	require.Equal(t, p.ID, usage.GuestProviderID)
	require.Nil(t, usage.ManagedCredit)
	require.Empty(t, usage.ExtraLimits)
}
