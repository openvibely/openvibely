package handler

import (
	"encoding/json"
	"github.com/labstack/echo/v4"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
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
	form := url.Values{"provider": {"openai_compatible"}, "preset_slug": {"openvibely"}, "custom_auth_method": {"oauth"}, "name": {"OpenVibely"}, "managed_reasoning_state": {"pending"}}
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

func TestManagedReasoningDiscoveryAndSettings(t *testing.T) {
	list, err := decodeOpenAICompatibleModels(strings.NewReader(`{"data":[{"id":"future-model","reasoning":{"supported":true,"can_disable":true,"supported_efforts":["high","max"],"effort_requires_thinking":true}}]}`))
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.NotNil(t, list[0].Reasoning)
	require.True(t, list[0].Reasoning.CanDisable)
	require.Nil(t, list[0].Reasoning.DefaultEnabled)
	require.Equal(t, []string{"high", "max"}, list[0].Reasoning.SupportedEfforts)
	for _, mode := range []string{"enabled", "disabled", ""} {
		t.Run(mode, func(t *testing.T) {
			form := url.Values{"provider": {"openai_compatible_openvibely"}, "managed_thinking": {mode}, "extra_body_json": {`{"untrusted":true}`}}
			req := httptest.NewRequest("POST", "/models", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			c := echo.New().NewContext(req, httptest.NewRecorder())
			agent := &models.LLMConfig{Provider: models.ProviderOpenAICompatible}
			require.NoError(t, applyOpenAICompatibleForm(c, agent))
			if mode == "" {
				require.Empty(t, agent.ExtraBodyJSON)
			} else {
				var body map[string]map[string]bool
				require.NoError(t, json.Unmarshal([]byte(agent.ExtraBodyJSON), &body))
				require.Equal(t, map[string]map[string]bool{"reasoning": {"enabled": mode == "enabled"}}, body)
			}
		})
	}
}

func TestManagedReasoningOAuthDiscovery(t *testing.T) {
	var payload any
	require.NoError(t, json.Unmarshal([]byte(`{"data":[{"id":"future-model","reasoning":{"supported":true,"can_disable":false,"default_enabled":true,"supported_efforts":["low","max"],"default_effort":"max","effort_requires_thinking":true}}]}`), &payload))
	result := enrichOpenAICompatibleModels(payload, llmcustomauth.Config{})
	require.Len(t, result, 1)
	require.NotNil(t, result[0].Reasoning)
	require.Equal(t, "max", result[0].Reasoning.DefaultEffort)
}

func TestManagedReasoningSavedAndReopened(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	_, e, repo := setupTestHandler(t)
	config := &models.LLMConfig{Name: "Managed reasoning", Provider: models.ProviderOpenAICompatible, Model: "future-model", PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth, ExtraBodyJSON: `{"reasoning":{"enabled":false}}`, ReasoningEffort: ""}
	require.NoError(t, repo.Create(targetOwnerContext(t), config))
	saved, err := repo.GetByID(targetOwnerContext(t), config.ID)
	require.NoError(t, err)
	require.Equal(t, config.ExtraBodyJSON, saved.ExtraBodyJSON)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest("GET", "/models/"+config.ID+"/edit-details", nil))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var details modelEditDetails
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &details))
	require.Equal(t, config.ExtraBodyJSON, details.ExtraBodyJSON)
}

func TestManagedReasoningFormDoesNotUseLocalModelRules(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	h, _, _ := setupTestHandler(t)
	for _, effort := range []string{"low", "high", "xhigh", "max", "future-effort"} {
		form := modelValidationForm("Managed " + effort)
		form.Set("provider", "openai_compatible_openvibely")
		form.Set("model", "future-model")
		form.Set("reasoning_effort", effort)
		form.Set("managed_thinking", "enabled")
		cfg := &models.LLMConfig{}
		require.NoError(t, h.normalizeBrowserModelForm(t.Context(), ownerFormValues(form), cfg, modelFormOptions{mode: modelFormCreate}))
		require.Equal(t, effort, cfg.ReasoningEffort)
		require.JSONEq(t, `{"reasoning":{"enabled":true}}`, cfg.ExtraBodyJSON)
	}
}

func TestManagedReasoningUnsupportedClearsSavedSettings(t *testing.T) {
	cfg := &models.LLMConfig{PresetSlug: "openvibely", ExtraBodyJSON: `{"reasoning":{"enabled":true}}`, ReasoningEffort: "high"}
	form := ownerFormValues(url.Values{"provider": {"openai_compatible_openvibely"}, "managed_reasoning_state": {"unsupported"}, "reasoning_effort": {"high"}, "managed_thinking": {"enabled"}})
	require.NoError(t, applyOpenAICompatibleForm(form, cfg))
	require.Empty(t, cfg.ExtraBodyJSON)
	require.Empty(t, cfg.ReasoningEffort)
}

func TestManagedReasoningPendingSavePreservesSettings(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	cfg := &models.LLMConfig{PresetSlug: "openvibely", ExtraBodyJSON: `{"reasoning":{"enabled":false}}`, ReasoningEffort: "high"}
	before := *cfg
	form := ownerFormValues(url.Values{"provider": {"openai_compatible_openvibely"}, "managed_reasoning_state": {"pending"}})
	require.ErrorContains(t, h.normalizeBrowserModelForm(t.Context(), form, cfg, modelFormOptions{mode: modelFormUpdate}), "load the model list")
	require.Equal(t, before, *cfg)
}

func TestManagedReasoningMissingEffortClearsSavedEffort(t *testing.T) {
	cfg := &models.LLMConfig{PresetSlug: "openvibely", ExtraBodyJSON: `{"reasoning":{"enabled":true}}`, ReasoningEffort: "high"}
	form := ownerFormValues(url.Values{"provider": {"openai_compatible_openvibely"}, "managed_reasoning_state": {"supported"}, "managed_thinking": {"enabled"}})
	require.NoError(t, applyOpenAICompatibleForm(form, cfg))
	require.Empty(t, cfg.ReasoningEffort)
	require.JSONEq(t, `{"reasoning":{"enabled":true}}`, cfg.ExtraBodyJSON)
}

func TestManagedCapabilitiesSavedFromModelDiscovery(t *testing.T) {
	cfg := &models.LLMConfig{Provider: models.ProviderOpenAICompatible, Model: "future-model", Temperature: 0.4}
	form := ownerFormValues(url.Values{"provider": {"openai_compatible_openvibely"}, "model": {"future-model"}, "managed_reasoning_state": {"supported"}, "managed_thinking": {"enabled"}, "reasoning_effort": {"high"}, "model_capabilities_json": {`{"model_id":"future-model","reasoning":{"supported":true,"can_disable":true,"supported_efforts":["high","max"],"effort_requires_thinking":true}}`}})
	require.NoError(t, applyOpenAICompatibleForm(form, cfg))
	require.Equal(t, []string{"high", "max"}, models.ConversationEfforts(*cfg))
	require.Equal(t, 0.4, cfg.Temperature)
	form["managed_thinking"] = []string{"disabled"}
	form["reasoning_effort"] = []string{""}
	require.NoError(t, applyOpenAICompatibleForm(form, cfg))
	require.Empty(t, models.ConversationEfforts(*cfg))
	delete(form, "model_capabilities_json")
	form["managed_reasoning_state"] = []string{"pending"}
	previous := cfg.ModelCapabilitiesJSON
	require.NoError(t, applyOpenAICompatibleForm(form, cfg))
	require.Equal(t, previous, cfg.ModelCapabilitiesJSON)
	form["model_capabilities_json"] = []string{`{"model_id":"other"}`}
	require.Error(t, applyOpenAICompatibleForm(form, cfg))
	form["model_capabilities_json"] = []string{`{"model_id":"future-model"}`}
	require.NoError(t, applyOpenAICompatibleForm(form, cfg))
	require.Empty(t, models.ConversationEfforts(*cfg))
}

func TestManagedSharedOAuthDraftSaveAndReuse(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	t.Setenv("OAUTH_REDIRECT_MODE", "localhost_manual")
	h, e, repo := setupTestHandler(t)
	form := url.Values{"provider": {"openai_compatible"}, "preset_slug": {"openvibely"}, "custom_auth_method": {"oauth"}, "name": {"OV one"}, "model": {"test"}, "oauth_connection_id": {"new"}}
	post := func(path string, values url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	rec := post("/models/oauth/setup", form)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var setup struct {
		SessionID string `json:"session_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &setup))
	t.Cleanup(func() { removeModelOAuthSetup(setup.SessionID) })
	require.NoError(t, h.finishModelOAuthSetup(setup.SessionID, "access", "refresh", 0, "", "ov-account", "ov@example.com", ""))
	form.Set("oauth_setup_session", setup.SessionID)
	rec = post("/models", form)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var saved map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved))
	require.NotEmpty(t, saved["oauth_connection_id"])
	first, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), saved["id"])
	require.NoError(t, err)
	require.Equal(t, "access", first.OAuthAccessToken)
	require.Equal(t, "ov@example.com", first.OAuthProviderDisplayName)
	form.Del("oauth_setup_session")
	form.Set("oauth_connection_id", first.OAuthConnectionID)
	form.Set("name", "OV two")
	rec = post("/models", form)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &saved))
	second, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), saved["id"])
	require.NoError(t, err)
	require.Equal(t, first.OAuthConnectionID, second.OAuthConnectionID)
	require.Equal(t, "access", second.OAuthAccessToken)
}
