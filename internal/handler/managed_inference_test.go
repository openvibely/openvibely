package handler

import (
	"encoding/json"
	"github.com/labstack/echo/v4"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestManagedInferencePreset(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	form := url.Values{"provider": {"openai_compatible_openvibely"}, "preset_slug": {"openvibely"}, "base_url": {"https://untrusted.test"}, "oauth_token_url": {"https://untrusted.test/token"}}
	req := httptest.NewRequest("POST", "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c := echo.New().NewContext(req, httptest.NewRecorder())
	provider, auth := resolveFormProviderAndAuth(c)
	require.Equal(t, models.ProviderOpenAICompatible, provider)
	require.Equal(t, models.AuthMethodOAuth, auth)
	agent := &models.LLMConfig{Provider: provider, AuthMethod: auth}
	require.NoError(t, applyOpenAICompatibleForm(c, agent))
	require.Equal(t, "https://openvibely.ai/inference/v1", agent.BaseURL)
	require.Equal(t, "https://openvibely.ai/oauth/token", agent.OAuthTokenURL)
	cfg, err := llmcustomauth.ParseConfig(agent.CustomAuthConfigJSON)
	require.NoError(t, err)
	require.True(t, cfg.PKCE)
	require.True(t, cfg.StandardTokenFields)
	require.True(t, cfg.RefreshIncludeClient)
	require.Equal(t, "form", cfg.TokenRequestFormat)
}
func TestManagedInferenceWorkspaceCredentialStaysOutOfModel(t *testing.T) {
	t.Setenv("AUTH_MODE", "")
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
	t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://openvibely.ai")
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "workspace-secret")
	agent := &models.LLMConfig{}
	configureManagedInference(agent)
	require.Equal(t, models.AuthMethodAPIKey, agent.AuthMethod)
	require.Empty(t, agent.APIKey)
	require.Empty(t, agent.OAuthAccessToken)
}

func TestManagedInferenceModalStartsOAuth(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	t.Setenv("OAUTH_REDIRECT_MODE", "localhost_manual")
	_, e, _ := setupTestHandler(t)
	form := url.Values{"provider": {"openai_compatible"}, "preset_slug": {"openvibely"}, "custom_auth_method": {"oauth"}, "name": {"OpenVibely"}}
	req := httptest.NewRequest("POST", "/models/oauth/setup", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var setup struct {
		SessionID string `json:"session_id"`
		URL       string `json:"authorization_url"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &setup))
	t.Cleanup(func() { removeModelOAuthSetup(setup.SessionID) })
	endpoint, err := url.Parse(setup.URL)
	require.NoError(t, err)
	require.Equal(t, "https://openvibely.ai/oauth/authorize", endpoint.Scheme+"://"+endpoint.Host+endpoint.Path)
	require.Equal(t, "openvibely", endpoint.Query().Get("client_id"))
	require.Equal(t, "S256", endpoint.Query().Get("code_challenge_method"))
	require.Len(t, endpoint.Query().Get("code_challenge"), 43)
	callback, err := url.Parse(endpoint.Query().Get("redirect_uri"))
	require.NoError(t, err)
	require.Equal(t, "localhost", callback.Hostname())
	require.Equal(t, "/callback", callback.Path)
}
