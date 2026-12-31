package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func assertOAuthCredentialStateCleared(t *testing.T, cfg *models.LLMConfig) {
	t.Helper()
	if cfg.OAuthAccessToken != "" || cfg.OAuthRefreshToken != "" || cfg.OAuthExpiresAt != 0 ||
		cfg.OAuthAccountID != "" || cfg.OAuthNeedsReauth || cfg.CustomAuthStateJSON != "" {
		t.Fatalf("OAuth credential state was not cleared: %#v", cfg)
	}
}

func TestDisconnectModelOAuthConnectionAffectsAllLinkedModels(t *testing.T) {
	_, e, repo, env := setupTestHandlerWithStores(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	first := &models.LLMConfig{Name: "Shared OpenAI one", Provider: models.ProviderOpenAI, Model: "gpt-one", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "secret-access", OAuthRefreshToken: "secret-refresh", OAuthExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	second := &models.LLMConfig{Name: "Shared OpenAI two", Provider: models.ProviderOpenAI, Model: "gpt-two", AuthMethod: models.AuthMethodOAuth}
	for _, cfg := range []*models.LLMConfig{first, second} {
		if err := repo.Create(ctx, cfg); err != nil {
			t.Fatalf("create %s: %v", cfg.Name, err)
		}
	}
	if err := env.Fixtures.LinkModelOAuthConnection(ctx, second.ID, first.OAuthConnectionID); err != nil {
		t.Fatalf("link OAuth connection: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/models/"+first.ID+"/oauth/disconnect", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("disconnect status = %d, body=%s", rec.Code, rec.Body.String())
	}
	for _, cfg := range []*models.LLMConfig{first, second} {
		loaded, err := repo.GetByID(ctx, cfg.ID)
		if err != nil {
			t.Fatalf("load %s: %v", cfg.Name, err)
		}
		if loaded.OAuthAccessToken != "" || loaded.OAuthRefreshToken != "" || !loaded.OAuthNeedsReauth || loaded.OAuthConnectionID != first.OAuthConnectionID {
			t.Fatalf("linked model did not inherit disconnected account state: %#v", loaded)
		}
	}
}

func TestOAuthConnectionManagementRoutesRenameMoveAndDelete(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	target := &models.LLMConfig{Name: "Managed OpenAI target", Provider: models.ProviderOpenAI, Model: "gpt-target", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "target-access", OAuthRefreshToken: "target-refresh"}
	moved := &models.LLMConfig{Name: "Managed OpenAI moved", Provider: models.ProviderOpenAI, Model: "gpt-moved", AuthMethod: models.AuthMethodOAuth}
	for _, cfg := range []*models.LLMConfig{target, moved} {
		if err := repo.Create(ctx, cfg); err != nil {
			t.Fatalf("create %s: %v", cfg.Name, err)
		}
	}
	abandonedConnectionID := moved.OAuthConnectionID

	renameForm := url.Values{"name": {"Team OpenAI"}}
	renameReq := httptest.NewRequest(http.MethodPost, "/models/oauth-connections/"+target.OAuthConnectionID+"/rename", strings.NewReader(renameForm.Encode()))
	renameReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	renameRec := httptest.NewRecorder()
	e.ServeHTTP(renameRec, renameReq)
	if renameRec.Code != http.StatusSeeOther {
		t.Fatalf("rename status = %d, body=%s", renameRec.Code, renameRec.Body.String())
	}

	moveForm := url.Values{"model_ids": {moved.ID}}
	moveReq := httptest.NewRequest(http.MethodPost, "/models/oauth-connections/"+target.OAuthConnectionID+"/models", strings.NewReader(moveForm.Encode()))
	moveReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	moveRec := httptest.NewRecorder()
	e.ServeHTTP(moveRec, moveReq)
	if moveRec.Code != http.StatusSeeOther {
		t.Fatalf("move status = %d, body=%s", moveRec.Code, moveRec.Body.String())
	}
	loaded, err := repo.GetByID(ctx, moved.ID)
	if err != nil {
		t.Fatalf("load moved model: %v", err)
	}
	if loaded.OAuthConnectionID != target.OAuthConnectionID || loaded.OAuthConnectionName != "Team OpenAI" {
		t.Fatalf("model did not move to renamed connection: %#v", loaded)
	}

	deleteReq := httptest.NewRequest(http.MethodPost, "/models/oauth-connections/"+abandonedConnectionID+"/delete", nil)
	deleteRec := httptest.NewRecorder()
	e.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusSeeOther {
		t.Fatalf("delete unreferenced status = %d, body=%s", deleteRec.Code, deleteRec.Body.String())
	}
	connection, err := repo.GetOAuthConnectionByID(ctx, abandonedConnectionID)
	if err != nil || connection != nil {
		t.Fatalf("unreferenced connection remained: %#v, %v", connection, err)
	}

	linkedDeleteReq := httptest.NewRequest(http.MethodPost, "/models/oauth-connections/"+target.OAuthConnectionID+"/delete", nil)
	linkedDeleteRec := httptest.NewRecorder()
	e.ServeHTTP(linkedDeleteRec, linkedDeleteReq)
	if linkedDeleteRec.Code != http.StatusConflict {
		t.Fatalf("delete linked status = %d, body=%s", linkedDeleteRec.Code, linkedDeleteRec.Body.String())
	}
}

func TestModelsPageKeepsOAuthAccountActionsInEditorNotModelCards(t *testing.T) {
	_, e, repo, env := setupTestHandlerWithStores(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	cfg := &models.LLMConfig{Name: "Shared Anthropic model", Provider: models.ProviderAnthropic, Model: "claude-sonnet", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "secret-access", OAuthRefreshToken: "secret-refresh", OAuthExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	if err := repo.Create(ctx, cfg); err != nil {
		t.Fatalf("create OAuth model: %v", err)
	}
	sibling := &models.LLMConfig{Name: "Shared Anthropic sibling", Provider: models.ProviderAnthropic, Model: "claude-opus", AuthMethod: models.AuthMethodOAuth}
	if err := repo.Create(ctx, sibling); err != nil {
		t.Fatalf("create sibling OAuth model: %v", err)
	}
	if err := env.Fixtures.LinkModelOAuthConnection(ctx, sibling.ID, cfg.OAuthConnectionID); err != nil {
		t.Fatalf("link sibling OAuth model: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/models", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("models status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Add provider") || strings.Contains(body, "model_oauth_connection_badge") {
		t.Fatal("legacy bookmark exposed the model editor")
	}
	if strings.Contains(body, "secret-access") || strings.Contains(body, "secret-refresh") {
		t.Fatal("Models page exposed OAuth credentials")
	}

	detailsReq := httptest.NewRequest(http.MethodGet, "/models/"+cfg.ID+"/edit-details", nil)
	detailsRec := httptest.NewRecorder()
	e.ServeHTTP(detailsRec, detailsReq)
	if detailsRec.Code != http.StatusOK {
		t.Fatalf("edit details status = %d, body=%s", detailsRec.Code, detailsRec.Body.String())
	}
	var details modelEditDetails
	if err := json.Unmarshal(detailsRec.Body.Bytes(), &details); err != nil {
		t.Fatalf("decode edit details: %v", err)
	}
	if !details.OAuthConnected || details.OAuthNeedsReauth {
		t.Fatalf("edit details OAuth status = connected %v needs_reauth %v", details.OAuthConnected, details.OAuthNeedsReauth)
	}
	if strings.Contains(detailsRec.Body.String(), "secret-access") || strings.Contains(detailsRec.Body.String(), "secret-refresh") {
		t.Fatal("edit details exposed OAuth credentials")
	}
}

func TestResolveProviderAndAuth(t *testing.T) {
	tests := []struct {
		name           string
		provider       string
		anthropicAuth  string
		openaiAuth     string
		authMethod     string
		wantProvider   models.LLMProvider
		wantAuthMethod models.AuthMethod
	}{
		{
			name:           "anthropic api key",
			provider:       "anthropic",
			anthropicAuth:  "api_key",
			openaiAuth:     "",
			authMethod:     "",
			wantProvider:   models.ProviderAnthropic,
			wantAuthMethod: models.AuthMethodAPIKey,
		},
		{
			name:           "anthropic subscription unsupported auth normalizes to oauth",
			provider:       "anthropic",
			anthropicAuth:  "subscription",
			openaiAuth:     "",
			authMethod:     "unsupported",
			wantProvider:   models.ProviderAnthropic,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "anthropic subscription oauth",
			provider:       "anthropic",
			anthropicAuth:  "subscription",
			openaiAuth:     "",
			authMethod:     "oauth",
			wantProvider:   models.ProviderAnthropic,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "anthropic subscription defaults to oauth when auth_method absent",
			provider:       "anthropic",
			anthropicAuth:  "subscription",
			openaiAuth:     "",
			authMethod:     "",
			wantProvider:   models.ProviderAnthropic,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "anthropic no auth type defaults to api key",
			provider:       "anthropic",
			anthropicAuth:  "",
			openaiAuth:     "",
			authMethod:     "",
			wantProvider:   models.ProviderAnthropic,
			wantAuthMethod: models.AuthMethodAPIKey,
		},
		{
			name:           "openai api key",
			provider:       "openai",
			anthropicAuth:  "",
			openaiAuth:     "api_key",
			authMethod:     "",
			wantProvider:   models.ProviderOpenAI,
			wantAuthMethod: models.AuthMethodAPIKey,
		},
		{
			name:           "openai subscription unsupported auth normalizes to oauth",
			provider:       "openai",
			anthropicAuth:  "",
			openaiAuth:     "subscription",
			authMethod:     "unsupported",
			wantProvider:   models.ProviderOpenAI,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "openai subscription oauth",
			provider:       "openai",
			anthropicAuth:  "",
			openaiAuth:     "subscription",
			authMethod:     "oauth",
			wantProvider:   models.ProviderOpenAI,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "openai subscription defaults to oauth when auth_method absent",
			provider:       "openai",
			anthropicAuth:  "",
			openaiAuth:     "subscription",
			authMethod:     "",
			wantProvider:   models.ProviderOpenAI,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "openai defaults to api key",
			provider:       "openai",
			anthropicAuth:  "",
			openaiAuth:     "",
			authMethod:     "",
			wantProvider:   models.ProviderOpenAI,
			wantAuthMethod: models.AuthMethodAPIKey,
		},
		{
			name:           "openai compatible api key",
			provider:       "openai_compatible",
			anthropicAuth:  "",
			openaiAuth:     "",
			authMethod:     "",
			wantProvider:   models.ProviderOpenAICompatible,
			wantAuthMethod: models.AuthMethodAPIKey,
		},
		{
			name:           "openrouter provider preset maps to openai compatible api key",
			provider:       "openai_compatible_openrouter",
			anthropicAuth:  "",
			openaiAuth:     "",
			authMethod:     "",
			wantProvider:   models.ProviderOpenAICompatible,
			wantAuthMethod: models.AuthMethodAPIKey,
		},
		{
			name:           "new provider preset maps to openai compatible api key",
			provider:       "openai_compatible_groq",
			anthropicAuth:  "",
			openaiAuth:     "",
			authMethod:     "",
			wantProvider:   models.ProviderOpenAICompatible,
			wantAuthMethod: models.AuthMethodAPIKey,
		},
		{
			name:           "excluded provider preset is not normalized to openai compatible",
			provider:       "openai_compatible_xai",
			anthropicAuth:  "",
			openaiAuth:     "",
			authMethod:     "",
			wantProvider:   models.LLMProvider("openai_compatible_xai"),
			wantAuthMethod: models.AuthMethodAPIKey,
		}, {
			name:           "ollama",
			provider:       "ollama",
			anthropicAuth:  "",
			openaiAuth:     "",
			authMethod:     "",
			wantProvider:   models.ProviderOllama,
			wantAuthMethod: models.AuthMethodAPIKey,
		}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotProvider, gotAuth := resolveProviderAndAuth(tt.provider, tt.anthropicAuth, tt.openaiAuth, tt.authMethod)
			if gotProvider != tt.wantProvider {
				t.Errorf("provider = %q, want %q", gotProvider, tt.wantProvider)
			}
			if gotAuth != tt.wantAuthMethod {
				t.Errorf("authMethod = %q, want %q", gotAuth, tt.wantAuthMethod)
			}
		})
	}
}

func TestListOpenAICompatibleAvailableModelsUsesBaseModelsEndpoint(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	var gotPath string
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"local-model"}]}`))
	}))
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?base_url="+url.QueryEscape(srv.URL+"/v1"), nil)
	req.Header.Set("X-OpenAI-Compatible-API-Key", "sk-test")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/models" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer sk-test" {
		t.Fatalf("auth = %q", gotAuth)
	}
	var out openAICompatibleModelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(out.Models) != 1 || out.Models[0].ID != "local-model" || out.ResolvedID != "local-model" {
		t.Fatalf("unexpected response: %+v", out)
	}
}

func TestListOpenAICompatibleAvailableModelsUsesSavedCustomHeaders(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	var gotAPIKey, gotRequiredHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-API-Key")
		gotRequiredHeader = r.Header.Get("X-Required-Header")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"configured-model"}]}`))
	}))
	defer srv.Close()

	agent := &models.LLMConfig{
		Name:                  "Configured discovery",
		Provider:              models.ProviderOpenAICompatible,
		AuthMethod:            models.AuthMethodAPIKey,
		Model:                 "configured-model",
		APIKey:                "saved-key",
		BaseURL:               srv.URL + "/v1",
		PresetSlug:            "vllm",
		AuthHeaderName:        "X-API-Key",
		AuthHeaderValuePrefix: "Token ",
		ExtraHeadersJSON:      `{"X-Required-Header":"required"}`,
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(llmcustomauth.Config{
			ModelsArrayPath: "models",
			ModelIDField:    "name",
		}),
	}
	if err := repo.Create(targetOwnerContext(t), agent); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?config_id="+url.QueryEscape(agent.ID), nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotAPIKey != "Token saved-key" || gotRequiredHeader != "required" {
		t.Fatalf("custom discovery headers = X-API-Key %q, X-Required-Header %q", gotAPIKey, gotRequiredHeader)
	}
	if !strings.Contains(rec.Body.String(), `"id":"configured-model"`) {
		t.Fatalf("unexpected discovered models: %s", rec.Body.String())
	}
}

func TestListOpenAICompatibleAvailableModelsUsesLiveEditsForSavedAPIKeyConfig(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	var gotLiveKey, gotStoredKey, gotRequiredHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLiveKey = r.Header.Get("X-Live-Key")
		gotStoredKey = r.Header.Get("X-Stored-Key")
		gotRequiredHeader = r.Header.Get("X-Required-Header")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"inventory":[{"slug":"live-model"}]}`))
	}))
	defer srv.Close()

	agent := &models.LLMConfig{
		Name:                  "Edited discovery",
		Provider:              models.ProviderOpenAICompatible,
		AuthMethod:            models.AuthMethodAPIKey,
		Model:                 "stored-model",
		APIKey:                "stored-key",
		BaseURL:               srv.URL,
		PresetSlug:            "custom",
		ModelsURL:             srv.URL + "/models",
		AuthHeaderName:        "X-Stored-Key",
		AuthHeaderValuePrefix: "Token ",
		ExtraHeadersJSON:      `{"X-Required-Header":"stored"}`,
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(llmcustomauth.Config{
			ModelsArrayPath: "data",
			ModelIDField:    "id",
		}),
	}
	if err := repo.Create(targetOwnerContext(t), agent); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?config_id="+url.QueryEscape(agent.ID), nil)
	req.Header.Set(openAICompatibleAPIKeyHeader, "live-key")
	req.Header.Set(openAICompatibleAuthHeaderNameHeader, "X-Live-Key")
	req.Header.Set(openAICompatibleAuthHeaderPrefixHeader, "")
	req.Header.Set(openAICompatibleExtraHeadersHeader, `{"X-Required-Header":"live"}`)
	req.Header.Set(openAICompatibleModelsArrayPathHeader, "inventory")
	req.Header.Set(openAICompatibleModelIDFieldHeader, "slug")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotLiveKey != "live-key" || gotStoredKey != "" || gotRequiredHeader != "live" {
		t.Fatalf("live discovery headers = X-Live-Key %q, X-Stored-Key %q, X-Required-Header %q", gotLiveKey, gotStoredKey, gotRequiredHeader)
	}
	if !strings.Contains(rec.Body.String(), `"id":"live-model"`) {
		t.Fatalf("unexpected discovered models: %s", rec.Body.String())
	}

	gotRequiredHeader = "not-requested"
	req = httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?config_id="+url.QueryEscape(agent.ID), nil)
	req.Header.Set(openAICompatibleAuthHeaderNameHeader, "X-Live-Key")
	req.Header.Set(openAICompatibleExtraHeadersHeader, `{}`)
	req.Header.Set(openAICompatibleModelsArrayPathHeader, "inventory")
	req.Header.Set(openAICompatibleModelIDFieldHeader, "slug")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected clearing live headers to succeed, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotRequiredHeader != "" {
		t.Fatalf("expected live discovery to clear saved required header, got %q", gotRequiredHeader)
	}
}

func TestListOpenAICompatibleAvailableModelsUsesUnsavedCustomRequestSettings(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	// Discovery probes endpoints concurrently, so the captured headers need a lock.
	var mu sync.Mutex
	var gotAPIKey, gotRequiredHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAPIKey = r.Header.Get("X-API-Key")
		gotRequiredHeader = r.Header.Get("X-Required-Header")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"live-model"}]}`))
	}))
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?base_url="+url.QueryEscape(srv.URL), nil)
	req.Header.Set(openAICompatibleAPIKeyHeader, "live-key")
	req.Header.Set(openAICompatibleAuthHeaderNameHeader, "X-API-Key")
	req.Header.Set(openAICompatibleAuthHeaderPrefixHeader, "")
	req.Header.Set(openAICompatibleExtraHeadersHeader, `{"X-Required-Header":"required"}`)
	req.Header.Set(openAICompatibleModelsArrayPathHeader, "models")
	req.Header.Set(openAICompatibleModelIDFieldHeader, "name")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if gotAPIKey != "live-key" || gotRequiredHeader != "required" {
		t.Fatalf("live discovery headers = X-API-Key %q, X-Required-Header %q", gotAPIKey, gotRequiredHeader)
	}
	if !strings.Contains(rec.Body.String(), `"id":"live-model"`) {
		t.Fatalf("unexpected discovered models: %s", rec.Body.String())
	}
}

func TestCustomOAuthModelDiscoveryUsesSharedExtraHeaders(t *testing.T) {
	var gotRequiredHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequiredHeader = r.Header.Get("X-Required-Header")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"oauth-model"}]}`))
	}))
	defer server.Close()

	h, _, repo := setupTestHandler(t)
	agent := &models.LLMConfig{
		Name:             "OAuth discovery headers",
		Provider:         models.ProviderOpenAICompatible,
		AuthMethod:       models.AuthMethodOAuth,
		Model:            "oauth-model",
		BaseURL:          server.URL,
		ModelsURL:        server.URL + "/models",
		OAuthAccessToken: "access-token",
		ExtraHeadersJSON: `{"X-Required-Header":"required"}`,
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(llmcustomauth.Config{
			Enabled: true,
		}),
	}
	if err := repo.Create(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), agent); err != nil {
		t.Fatal(err)
	}

	found, err := h.fetchCustomOpenAICompatibleModels(
		persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID),
		llmcustomauth.NewHTTPClient(time.Second),
		agent.ModelsURL,
		*agent,
	)
	if err != nil {
		t.Fatal(err)
	}
	if gotRequiredHeader != "required" {
		t.Fatalf("X-Required-Header = %q", gotRequiredHeader)
	}
	if len(found) != 1 || found[0].ID != "oauth-model" {
		t.Fatalf("unexpected discovered models: %+v", found)
	}
}

func TestListOpenAICompatibleAvailableModelsRejectsUnsavedEndpointChanges(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	agent := &models.LLMConfig{
		Name:       "Configured discovery",
		Provider:   models.ProviderOpenAICompatible,
		AuthMethod: models.AuthMethodAPIKey,
		Model:      "configured-model",
		BaseURL:    "https://saved.example.test/v1",
		ModelsURL:  "https://saved.example.test/models",
	}
	if err := repo.Create(targetOwnerContext(t), agent); err != nil {
		t.Fatal(err)
	}

	query := url.Values{
		"config_id":  {agent.ID},
		"base_url":   {"https://edited.example.test/v1"},
		"models_url": {"https://edited.example.test/models"},
	}
	req := httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?"+query.Encode(), nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "save endpoint changes") {
		t.Fatalf("unexpected response: %s", rec.Body.String())
	}
}

func TestCustomOAuthModelDiscoveryRejectsStaleConfigurationBeforeRequest(t *testing.T) {
	requested := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requested = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"model"}]}`))
	}))
	defer server.Close()

	h, _, repo := setupTestHandler(t)
	cfg := llmcustomauth.Config{Enabled: true}
	agent := &models.LLMConfig{
		Name:                 "Revision guarded discovery",
		Provider:             models.ProviderOpenAICompatible,
		AuthMethod:           models.AuthMethodOAuth,
		Model:                "model",
		BaseURL:              server.URL,
		ModelsURL:            server.URL + "/models",
		OAuthAccessToken:     "access-token",
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
	}
	if err := repo.Create(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), agent); err != nil {
		t.Fatal(err)
	}
	snapshot := *agent
	current, err := repo.GetByID(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	current.Name = "Edited while discovery was queued"
	if err := repo.Update(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), current); err != nil {
		t.Fatal(err)
	}

	_, err = h.fetchCustomOpenAICompatibleModels(
		persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID),
		llmcustomauth.NewHTTPClient(time.Second),
		snapshot.ModelsURL,
		snapshot,
	)
	if err == nil || !strings.Contains(err.Error(), "configuration changed") {
		t.Fatalf("discovery error = %v", err)
	}
	if requested {
		t.Fatal("stale discovery made an outbound request")
	}
}

func TestListOpenAICompatibleAvailableModelsFallsBackToV1Models(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	var mu sync.Mutex
	var paths []string
	modelsRequested := make(chan struct{})
	var modelsRequestedOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/models" {
			modelsRequestedOnce.Do(func() { close(modelsRequested) })
			http.NotFound(w, r)
			return
		}
		select {
		case <-modelsRequested:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"fallback-model"},{"id":"other-model"}]}`))
	}))
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?base_url="+url.QueryEscape(srv.URL), nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	if len(gotPaths) != 2 || !containsModelDiscoveryPath(gotPaths, "/models") || !containsModelDiscoveryPath(gotPaths, "/v1/models") {
		t.Fatalf("paths = %#v", gotPaths)
	}
	var out openAICompatibleModelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(out.TriedURLs) != 2 || out.TriedURLs[0] != srv.URL+"/models" || out.TriedURLs[1] != srv.URL+"/v1/models" {
		t.Fatalf("tried_urls = %#v", out.TriedURLs)
	}
	if len(out.Models) != 2 || out.ResolvedID != "" {
		t.Fatalf("unexpected response: %+v", out)
	}
}

func TestListOpenAICompatibleAvailableModelsRacesSlowModelsWithFastV1Fallback(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	modelsStarted := make(chan struct{})
	modelsFinished := make(chan struct{})
	modelsCancelled := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var startOnce, cancelOnce sync.Once
	var raced atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			// Never answers on its own: a discovery path that waited for this probe would hang.
			defer close(modelsFinished)
			startOnce.Do(func() { close(modelsStarted) })
			select {
			case <-r.Context().Done():
				cancelOnce.Do(func() { close(modelsCancelled) })
			case <-release:
				http.NotFound(w, r)
			}
		case "/v1/models":
			select {
			case <-modelsStarted:
			case <-time.After(5 * time.Second):
				http.Error(w, "slow probe did not start", http.StatusGatewayTimeout)
				return
			}
			select {
			case <-modelsFinished:
			default:
				raced.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"fast-fallback-model"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?base_url="+url.QueryEscape(srv.URL), nil)
	rec := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		e.ServeHTTP(rec, req)
		close(served)
	}()
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("fallback discovery waited on the unanswered /models probe")
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// Before #1263, discovery waited for /models to finish before trying /v1/models.
	if !raced.Load() {
		t.Fatal("/v1/models was requested only after /models finished; expected the probes to race")
	}
	select {
	case <-modelsCancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("slow /models fallback request was not cancelled after fast fallback success")
	}
	var out openAICompatibleModelsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(out.Models) != 1 || out.Models[0].ID != "fast-fallback-model" || out.ResolvedID != "fast-fallback-model" {
		t.Fatalf("unexpected response: %+v", out)
	}
}

func TestListOpenAICompatibleAvailableModelsCancelsProviderRequestWhenClientContextCancels(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	started := make(chan struct{})
	providerCancelled := make(chan struct{})
	var startedOnce, cancelledOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
			cancelledOnce.Do(func() { close(providerCancelled) })
		case <-time.After(2 * time.Second):
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?base_url="+url.QueryEscape(srv.URL+"/v1"), nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		e.ServeHTTP(rec, req)
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("provider request did not start")
	}
	cancel()
	select {
	case <-providerCancelled:
	case <-time.After(350 * time.Millisecond):
		t.Fatal("provider request did not observe client context cancellation")
	}
	select {
	case <-done:
	case <-time.After(350 * time.Millisecond):
		t.Fatal("handler did not return promptly after client context cancellation")
	}
}

func TestListOpenAICompatibleAvailableModelsExplicitModelsURLOnlyRequestsExplicitURL(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.URL.Path != "/custom/catalog" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"explicit-model"}]}`))
	}))
	defer srv.Close()

	query := url.Values{
		"base_url":   {srv.URL + "/v1"},
		"models_url": {srv.URL + "/custom/catalog"},
	}
	req := httptest.NewRequest(http.MethodGet, "/models/openai-compatible/available?"+query.Encode(), nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	if len(gotPaths) != 1 || gotPaths[0] != "/custom/catalog" {
		t.Fatalf("explicit models_url should be the only request, paths = %#v", gotPaths)
	}
}

func containsModelDiscoveryPath(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestCreateModel_Mixture(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	agg := &models.LLMConfig{Name: "Aggregator", Provider: models.ProviderTest, Model: "agg"}
	ref := &models.LLMConfig{Name: "Reference", Provider: models.ProviderTest, Model: "ref"}
	if err := llmConfigRepo.Create(ctx, agg); err != nil {
		t.Fatalf("create aggregator: %v", err)
	}
	if err := llmConfigRepo.Create(ctx, ref); err != nil {
		t.Fatalf("create reference: %v", err)
	}

	form := url.Values{}
	form.Set("name", "Research Mixture")
	form.Set("provider", "mixture")
	form.Set("model", "research-heavy")
	form.Set("mixture_enabled", "on")
	form.Set("mixture_aggregator_id", agg.ID)
	form.Add("mixture_reference_ids", ref.ID)
	form.Set("mixture_reference_timeout_seconds", "45")
	form.Set("mixture_max_reference_workers", "4")
	form.Set("mixture_reference_temperature", "0.7")
	form.Set("mixture_aggregator_temperature", "0.2")
	form.Set("temperature", "0.9")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}
	configs, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var created *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "Research Mixture" {
			created = &configs[i]
			break
		}
	}
	if created == nil {
		t.Fatal("created mixture not found")
	}
	if created.Provider != models.ProviderMixture || created.AuthMethod != models.AuthMethodAPIKey || created.APIKey != "" {
		t.Fatalf("unexpected mixture provider/auth: %+v", created)
	}
	var cfg struct {
		Enabled         bool `json:"enabled"`
		ReferenceModels []struct {
			AgentConfigID string `json:"agent_config_id"`
			Provider      string `json:"provider"`
			Model         string `json:"model"`
			Label         string `json:"label"`
		} `json:"reference_models"`
		Aggregator struct {
			AgentConfigID string `json:"agent_config_id"`
			Provider      string `json:"provider"`
			Model         string `json:"model"`
			Label         string `json:"label"`
		} `json:"aggregator"`
		ReferenceTimeoutSeconds int     `json:"reference_timeout_seconds"`
		MaxReferenceWorkers     int     `json:"max_reference_workers"`
		ReferenceTemperature    float64 `json:"reference_temperature"`
		AggregatorTemperature   float64 `json:"aggregator_temperature"`
	}
	if err := json.Unmarshal([]byte(created.MixtureConfigJSON), &cfg); err != nil {
		t.Fatalf("unmarshal mixture config: %v", err)
	}
	if created.Model != "research-heavy" {
		t.Fatalf("expected submitted mixture model id to persist, got %q", created.Model)
	}
	if created.Temperature != 0 {
		t.Fatalf("expected unused top-level mixture temperature to be zero, got %v", created.Temperature)
	}
	if cfg.ReferenceTemperature != 0.7 || cfg.AggregatorTemperature != 0.2 {
		t.Fatalf("expected mixture temperatures 0.7/0.2, got %v/%v", cfg.ReferenceTemperature, cfg.AggregatorTemperature)
	}
	if !cfg.Enabled || cfg.Aggregator.AgentConfigID != agg.ID || cfg.Aggregator.Label != "Aggregator" || len(cfg.ReferenceModels) != 1 || cfg.ReferenceModels[0].AgentConfigID != ref.ID || cfg.ReferenceTimeoutSeconds != 45 || cfg.MaxReferenceWorkers != 4 {
		t.Fatalf("unexpected mixture config: %s", created.MixtureConfigJSON)
	}
}

func TestCreateModel_NonMixturePreservesTemperature(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Temperature Model")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "api_key")
	form.Set("model", "gpt-5.5")
	form.Set("api_key", "sk-test")
	form.Set("temperature", "0.35")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for i := range configs {
		if configs[i].Name == "Temperature Model" {
			if configs[i].Temperature != 0.35 {
				t.Fatalf("expected non-mixture temperature 0.35, got %v", configs[i].Temperature)
			}
			return
		}
	}
	t.Fatal("created non-mixture model not found")
}

func TestCreateModel_RejectsBlankNameWithoutInsert(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	before, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list before create: %v", err)
	}

	form := modelValidationForm(" \t\n ")
	rec := postForm(e, "/models", form)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Model name is required") {
		t.Fatalf("expected controlled blank-name 400, got %d: %s", rec.Code, rec.Body.String())
	}
	after, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list after create: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("blank create mutated rows: before=%d after=%d", len(before), len(after))
	}
}

func TestCreateModel_RejectsBlankRunnableModelSlugWithoutInsert(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	tests := []struct {
		name       string
		provider   string
		modelValue *string
		customize  func(url.Values)
	}{
		{name: "anthropic missing", provider: "anthropic", modelValue: nil},
		{name: "anthropic empty", provider: "anthropic", modelValue: ptrString("")},
		{name: "anthropic whitespace", provider: "anthropic", modelValue: ptrString(" \t\n ")},
		{name: "openai missing", provider: "openai", modelValue: nil, customize: func(form url.Values) { form.Set("openai_auth_type", "api_key") }},
		{name: "openai empty", provider: "openai", modelValue: ptrString(""), customize: func(form url.Values) { form.Set("openai_auth_type", "api_key") }},
		{name: "openai whitespace", provider: "openai", modelValue: ptrString(" \t\n "), customize: func(form url.Values) { form.Set("openai_auth_type", "api_key") }},
		{name: "openai compatible missing", provider: "openai_compatible", modelValue: nil, customize: configureOpenAICompatibleValidationForm},
		{name: "openai compatible empty", provider: "openai_compatible", modelValue: ptrString(""), customize: configureOpenAICompatibleValidationForm},
		{name: "openai compatible whitespace", provider: "openai_compatible", modelValue: ptrString(" \t\n "), customize: configureOpenAICompatibleValidationForm},
		{name: "ollama missing", provider: "ollama", modelValue: nil},
		{name: "ollama empty", provider: "ollama", modelValue: ptrString("")},
		{name: "ollama whitespace", provider: "ollama", modelValue: ptrString(" \t\n ")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, err := llmConfigRepo.List(ctx)
			if err != nil {
				t.Fatalf("list before create: %v", err)
			}

			form := modelValidationForm("Blank Slug " + tt.name)
			form.Set("provider", tt.provider)
			form.Del("model")
			if tt.modelValue != nil {
				form.Set("model", *tt.modelValue)
			}
			if tt.customize != nil {
				tt.customize(form)
			}
			rec := postForm(e, "/models", form)

			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Model identifier is required") {
				t.Fatalf("expected controlled blank-model 400, got %d: %s", rec.Code, rec.Body.String())
			}
			after, err := llmConfigRepo.List(ctx)
			if err != nil {
				t.Fatalf("list after create: %v", err)
			}
			if len(after) != len(before) {
				t.Fatalf("blank model create mutated rows: before=%d after=%d", len(before), len(after))
			}
		})
	}
}

func TestDeleteModel_RejectsRetiredReplacement(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	original, err := repo.GetDefault(ctx)
	if err != nil || original == nil {
		t.Fatalf("default: %v", err)
	}
	retired := &models.LLMConfig{Name: "Retired Replacement", Provider: models.ProviderAnthropic, Model: "retired-test-model"}
	if err := repo.Create(ctx, retired); err != nil {
		t.Fatal(err)
	}
	rec := htmxDelete(e, "/models/"+original.ID+"?new_default_id="+retired.ID)
	assertCode(t, rec, http.StatusBadRequest)
	if !strings.Contains(rec.Body.String(), "no longer supported") {
		t.Fatalf("response: %s", rec.Body.String())
	}
	current, err := repo.GetDefault(ctx)
	if err != nil || current == nil || current.ID != original.ID {
		t.Fatal("rejected replacement changed or deleted default")
	}
}

func TestCreateModel_NormalizesAnthropicCatalogID(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	form := modelValidationForm("Canonical Anthropic")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "api_key")
	form.Set("model", " CLAUDE-SONNET-5-5 ")
	form.Set("reasoning_effort", "xhigh")
	rec := htmxPost(e, "/models", form)
	assertCode(t, rec, http.StatusOK)
	configs, err := repo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, cfg := range configs {
		if cfg.Name == "Canonical Anthropic" {
			if cfg.Model != "claude-sonnet-5-5" {
				t.Fatalf("saved model = %q", cfg.Model)
			}
			if cfg.ReasoningEffort != "xhigh" {
				t.Fatalf("saved reasoning effort = %q, want xhigh", cfg.ReasoningEffort)
			}
			return
		}
	}
	t.Fatal("created model missing")
}

func TestCreateModel_Haiku55PersistsEffortAndClearsUnsupportedTemperature(t *testing.T) {
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
		t.Run(effort, func(t *testing.T) {
			_, e, repo := setupTestHandler(t)
			form := modelValidationForm("Haiku 5.5 " + effort)
			form.Set("model", "claude-haiku-5-5")
			form.Set("reasoning_effort", effort)
			form.Set("temperature", "0.8")
			form.Set("provider_context_window", "1000000")
			rec := htmxPost(e, "/models", form)
			if rec.Code != http.StatusOK {
				t.Fatalf("create model: status %d: %s", rec.Code, rec.Body.String())
			}

			configs, err := repo.List(targetOwnerContext(t))
			if err != nil {
				t.Fatalf("list configs: %v", err)
			}
			for _, config := range configs {
				if config.Name != "Haiku 5.5 "+effort {
					continue
				}
				if config.Provider != models.ProviderAnthropic || config.Model != "claude-haiku-5-5" {
					t.Fatalf("saved provider/model = %s/%q, want anthropic/claude-haiku-5-5", config.Provider, config.Model)
				}
				if config.ReasoningEffort != effort {
					t.Fatalf("saved effort = %q, want %q", config.ReasoningEffort, effort)
				}
				if config.Temperature != 0 {
					t.Fatalf("saved temperature = %v, want 0 for unsupported model setting", config.Temperature)
				}
				if config.ProviderContextWindow != 200000 || config.ProviderMaxOutputTokens != 128000 {
					t.Fatalf("saved provider limits = (%d, %d), want (200000, 128000)", config.ProviderContextWindow, config.ProviderMaxOutputTokens)
				}
				return
			}
			t.Fatalf("created model %q not found", "Haiku 5.5 "+effort)
		})
	}
}

func TestUpdateModel_Haiku55ClearsPreviouslySavedTemperature(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	agent := &models.LLMConfig{
		Name:        "Stale Haiku 5.5",
		Provider:    models.ProviderAnthropic,
		Model:       "claude-haiku-5-5",
		AuthMethod:  models.AuthMethodAPIKey,
		APIKey:      "test-key",
		Temperature: 0.7,
	}
	if err := repo.Create(targetOwnerContext(t), agent); err != nil {
		t.Fatalf("create stale model config: %v", err)
	}

	form := modelValidationForm(agent.Name)
	form.Set("model", "claude-haiku-5-5")
	form.Set("reasoning_effort", "xhigh")
	form.Set("temperature", "0.9")
	rec := postForm(e, "/models/"+agent.ID, form)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("update model: status %d: %s", rec.Code, rec.Body.String())
	}
	updated, err := repo.GetByID(targetOwnerContext(t), agent.ID)
	if err != nil {
		t.Fatalf("get updated config: %v", err)
	}
	if updated.Temperature != 0 {
		t.Fatalf("saved stale temperature = %v, want 0", updated.Temperature)
	}
	if updated.ReasoningEffort != "xhigh" {
		t.Fatalf("saved effort = %q, want xhigh", updated.ReasoningEffort)
	}
}

func TestCreateModel_Haiku55PersistsOAuthSelection(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	form := modelValidationForm("Haiku 5.5 OAuth")
	form.Set("anthropic_auth_type", "oauth")
	form.Set("model", "claude-haiku-5-5")
	form.Set("reasoning_effort", "medium")
	rec := htmxPost(e, "/models", form)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected Haiku 5.5 OAuth selection to save, got %d: %s", rec.Code, rec.Body.String())
	}
	configs, err := repo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatalf("list configs: %v", err)
	}
	for _, config := range configs {
		if config.Name == "Haiku 5.5 OAuth" {
			if config.Model != "claude-haiku-5-5" || config.AuthMethod != models.AuthMethodOAuth || config.ReasoningEffort != "medium" {
				t.Fatalf("unexpected OAuth model selection: %s/%s/%s", config.Model, config.AuthMethod, config.ReasoningEffort)
			}
			return
		}
	}
	t.Fatal("Haiku 5.5 OAuth configuration was not saved")
}

func TestCreateModel_HTMXRejectsDuplicateNormalizedNameWithoutInsert(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	existing := &models.LLMConfig{Name: "Production", Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodAPIKey, Model: "claude-sonnet-4-5-20250929"}
	if err := llmConfigRepo.Create(ctx, existing); err != nil {
		t.Fatalf("create existing model: %v", err)
	}
	before, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list before duplicate create: %v", err)
	}

	form := modelValidationForm(" production ")
	rec := htmxPost(e, "/models", form)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "already exists") {
		t.Fatalf("expected controlled duplicate-name 400, got %d: %s", rec.Code, rec.Body.String())
	}
	after, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list after duplicate create: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("duplicate create mutated rows: before=%d after=%d", len(before), len(after))
	}
}

func TestUpdateModel_PostRejectsBlankNameWithoutMutation(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	agent, err := llmConfigRepo.GetDefault(ctx)
	if err != nil || agent == nil {
		t.Fatalf("expected seeded default model, got %v", err)
	}
	original := *agent

	form := modelValidationForm("   ")
	rec := postForm(e, "/models/"+agent.ID, form)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Model name is required") {
		t.Fatalf("expected controlled blank-name 400, got %d: %s", rec.Code, rec.Body.String())
	}
	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get updated model: %v", err)
	}
	if updated.Name != original.Name || updated.Model != original.Model || updated.Provider != original.Provider {
		t.Fatalf("blank update mutated model: before=%+v after=%+v", original, updated)
	}
}

func TestCreateModelRejectsRetiredAnthropicSonnet45(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	for _, auth := range []string{"api_key", "oauth"} {
		t.Run(auth, func(t *testing.T) {
			form := modelValidationForm("Sonnet 4.5")
			form.Set("model", "claude-sonnet-4-5-20250929")
			form.Set("anthropic_auth_type", auth)
			form.Set("auth_method", auth)
			rec := postForm(e, "/models", form)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "claude-sonnet-4-5-20250929") {
				t.Fatalf("expected model rejection, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestUpdateModelRetiredDoesNotSilentlySwitch(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	agent := &models.LLMConfig{Name: "Retired configuration", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, Model: "gpt-5.2-codex"}
	if err := repo.Create(ctx, agent); err != nil {
		t.Fatal(err)
	}
	form := modelValidationForm("New name")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "api_key")
	form.Set("model", agent.Model)
	rec := postForm(e, "/models/"+agent.ID, form)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unsupported") {
		t.Fatalf("expected explicit retirement error, got %d: %s", rec.Code, rec.Body.String())
	}
	got, err := repo.GetByID(ctx, agent.ID)
	if err != nil || got == nil {
		t.Fatalf("load configuration: %v", err)
	}
	if got.Model != agent.Model || got.Name != agent.Name {
		t.Fatal("rejected update changed saved configuration")
	}
}

func TestUpdateModel_RejectsBlankRunnableModelSlugWithoutMutation(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	tests := []struct {
		name      string
		agent     *models.LLMConfig
		customize func(url.Values)
	}{
		{name: "anthropic", agent: &models.LLMConfig{Name: "Runnable Anthropic", Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodAPIKey, Model: "claude-sonnet-4-5-20250929"}},
		{name: "openai", agent: &models.LLMConfig{Name: "Runnable OpenAI", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, Model: "gpt-5.5"}, customize: func(form url.Values) { form.Set("openai_auth_type", "api_key") }},
		{name: "openai compatible", agent: &models.LLMConfig{Name: "Runnable Compatible", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey, Model: "vendor/model", BaseURL: "https://api.example.test/v1/", Transport: "chat_completions", PresetSlug: "custom"}, customize: configureOpenAICompatibleValidationForm},
		{name: "ollama", agent: &models.LLMConfig{Name: "Runnable Ollama", Provider: models.ProviderOllama, AuthMethod: models.AuthMethodAPIKey, Model: "llama3"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := *tt.agent
			if err := llmConfigRepo.Create(ctx, &agent); err != nil {
				t.Fatalf("create model: %v", err)
			}
			original := agent

			form := modelValidationForm(agent.Name)
			form.Set("provider", string(agent.Provider))
			form.Set("model", " \t\n ")
			if tt.customize != nil {
				tt.customize(form)
			}
			rec := htmxPut(e, "/models/"+agent.ID, form)

			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Model identifier is required") {
				t.Fatalf("expected controlled blank-model 400, got %d: %s", rec.Code, rec.Body.String())
			}
			updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
			if err != nil {
				t.Fatalf("get updated model: %v", err)
			}
			if updated.Model != original.Model || updated.Provider != original.Provider || updated.Name != original.Name {
				t.Fatalf("blank model update mutated model: before=%+v after=%+v", original, updated)
			}
		})
	}
}

func TestUpdateModel_HTMXRejectsDuplicateNormalizedNameWithoutMutation(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	alpha := &models.LLMConfig{Name: "Alpha", Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodAPIKey, Model: "claude-sonnet-4-5-20250929"}
	beta := &models.LLMConfig{Name: "Beta", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, Model: "gpt-5.5"}
	for _, cfg := range []*models.LLMConfig{alpha, beta} {
		if err := llmConfigRepo.Create(ctx, cfg); err != nil {
			t.Fatalf("create %s model: %v", cfg.Name, err)
		}
	}
	original := *beta

	form := modelValidationForm(" alpha ")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "api_key")
	form.Set("model", beta.Model)
	rec := htmxPut(e, "/models/"+beta.ID, form)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "already exists") {
		t.Fatalf("expected controlled duplicate-name 400, got %d: %s", rec.Code, rec.Body.String())
	}
	updated, err := llmConfigRepo.GetByID(ctx, beta.ID)
	if err != nil {
		t.Fatalf("get updated model: %v", err)
	}
	if updated.Name != original.Name || updated.Model != original.Model || updated.Provider != original.Provider {
		t.Fatalf("duplicate update mutated model: before=%+v after=%+v", original, updated)
	}
}

func TestUpdateModel_AllowsOwnNormalizedNameAndPersistsTrimmedName(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	agent := &models.LLMConfig{Name: "Stable Name", Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodAPIKey, Model: "claude-sonnet-4-6"}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create model: %v", err)
	}

	form := modelValidationForm("  Stable Name  ")
	rec := postForm(e, "/models/"+agent.ID, form)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected own normalized name update to succeed, got %d: %s", rec.Code, rec.Body.String())
	}
	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get updated model: %v", err)
	}
	if updated.Name != "Stable Name" {
		t.Fatalf("expected trimmed model name to persist, got %q", updated.Name)
	}
}

func modelValidationForm(name string) url.Values {
	form := url.Values{}
	form.Set("name", name)
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "api_key")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("temperature", "0")
	return form
}

func configureOpenAICompatibleValidationForm(form url.Values) {
	form.Set("base_url", "https://api.example.test/v1/")
	form.Set("transport", "chat_completions")
	form.Set("preset_slug", "custom")
}

func ptrString(value string) *string {
	return &value
}

func TestCreateModel_MixtureDefaultsBlankModel(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	agg := &models.LLMConfig{Name: "Aggregator", Provider: models.ProviderTest, Model: "agg"}
	ref := &models.LLMConfig{Name: "Reference", Provider: models.ProviderTest, Model: "ref"}
	for _, cfg := range []*models.LLMConfig{agg, ref} {
		if err := llmConfigRepo.Create(ctx, cfg); err != nil {
			t.Fatalf("create %s: %v", cfg.Name, err)
		}
	}

	form := url.Values{}
	form.Set("name", "Browser Mixture")
	form.Set("provider", "mixture")
	form.Set("model", "")
	form.Set("mixture_enabled", "on")
	form.Set("mixture_aggregator_id", agg.ID)
	form.Add("mixture_reference_ids", ref.ID)

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for i := range configs {
		if configs[i].Name == "Browser Mixture" {
			if configs[i].Model != "default" {
				t.Fatalf("expected blank mixture model to default to virtual id, got %q", configs[i].Model)
			}
			return
		}
	}
	t.Fatal("created mixture not found")
}

func TestCreateModel_MixtureAllowsAggregatorAsReference(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	agg := &models.LLMConfig{Name: "Aggregator", Provider: models.ProviderTest, Model: "agg"}
	if err := llmConfigRepo.Create(ctx, agg); err != nil {
		t.Fatalf("create aggregator: %v", err)
	}

	form := url.Values{}
	form.Set("name", "Self Review Mixture")
	form.Set("provider", "mixture")
	form.Set("model", "self-review")
	form.Set("mixture_enabled", "on")
	form.Set("mixture_aggregator_id", agg.ID)
	form.Add("mixture_reference_ids", agg.ID)

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for i := range configs {
		if configs[i].Name != "Self Review Mixture" {
			continue
		}
		var cfg struct {
			Aggregator struct {
				AgentConfigID string `json:"agent_config_id"`
			} `json:"aggregator"`
			ReferenceModels []struct {
				AgentConfigID string `json:"agent_config_id"`
			} `json:"reference_models"`
		}
		if err := json.Unmarshal([]byte(configs[i].MixtureConfigJSON), &cfg); err != nil {
			t.Fatalf("unmarshal mixture config: %v", err)
		}
		if cfg.Aggregator.AgentConfigID != agg.ID || len(cfg.ReferenceModels) != 1 || cfg.ReferenceModels[0].AgentConfigID != agg.ID {
			t.Fatalf("expected aggregator to also be saved as reference, got %s", configs[i].MixtureConfigJSON)
		}
		return
	}
	t.Fatal("created mixture not found")
}

func TestCreateModel_MixtureCommaSeparatedReferenceOrder(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	agg := &models.LLMConfig{Name: "Aggregator", Provider: models.ProviderTest, Model: "agg"}
	refA := &models.LLMConfig{Name: "Reference A", Provider: models.ProviderTest, Model: "ref-a"}
	refB := &models.LLMConfig{Name: "Reference B", Provider: models.ProviderTest, Model: "ref-b"}
	for _, cfg := range []*models.LLMConfig{agg, refA, refB} {
		if err := llmConfigRepo.Create(ctx, cfg); err != nil {
			t.Fatalf("create %s: %v", cfg.Name, err)
		}
	}

	form := url.Values{}
	form.Set("name", "Ordered Mixture")
	form.Set("provider", "mixture")
	form.Set("model", "ordered")
	form.Set("mixture_enabled", "on")
	form.Set("mixture_aggregator_id", agg.ID)
	form.Set("mixture_reference_ids", refB.ID+","+refA.ID)

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var created *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "Ordered Mixture" {
			created = &configs[i]
			break
		}
	}
	if created == nil {
		t.Fatal("created mixture not found")
	}
	var cfg struct {
		ReferenceModels []struct {
			AgentConfigID string `json:"agent_config_id"`
		} `json:"reference_models"`
	}
	if err := json.Unmarshal([]byte(created.MixtureConfigJSON), &cfg); err != nil {
		t.Fatalf("unmarshal mixture config: %v", err)
	}
	if len(cfg.ReferenceModels) != 2 || cfg.ReferenceModels[0].AgentConfigID != refB.ID || cfg.ReferenceModels[1].AgentConfigID != refA.ID {
		t.Fatalf("expected comma-separated fallback reference order [%s %s], got %+v in %s", refB.ID, refA.ID, cfg.ReferenceModels, created.MixtureConfigJSON)
	}
}

func TestUpdateModel_Mixture(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	agg := &models.LLMConfig{Name: "Aggregator", Provider: models.ProviderTest, Model: "agg"}
	ref := &models.LLMConfig{Name: "Reference", Provider: models.ProviderTest, Model: "ref"}
	mixture := &models.LLMConfig{Name: "Old Mixture", Provider: models.ProviderMixture, Model: "default", Temperature: 0.8, MixtureConfigJSON: `{"enabled":false,"aggregator":{"agent_config_id":"placeholder"}}`}
	for _, cfg := range []*models.LLMConfig{agg, ref, mixture} {
		if err := llmConfigRepo.Create(ctx, cfg); err != nil {
			t.Fatalf("create %s: %v", cfg.Name, err)
		}
	}
	form := url.Values{}
	form.Set("name", "Edited Mixture")
	form.Set("provider", "mixture")
	form.Set("model", "edited")
	form.Set("mixture_enabled", "on")
	form.Set("mixture_aggregator_id", agg.ID)
	form.Add("mixture_reference_ids", ref.ID)
	req := httptest.NewRequest(http.MethodPut, "/models/"+mixture.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}
	updated, err := llmConfigRepo.GetByID(ctx, mixture.ID)
	if err != nil {
		t.Fatalf("get updated: %v", err)
	}
	if updated.Name != "Edited Mixture" || !strings.Contains(updated.MixtureConfigJSON, ref.ID) {
		t.Fatalf("mixture not updated: %+v", updated)
	}
	if updated.Temperature != 0 {
		t.Fatalf("expected stale top-level mixture temperature to be cleared, got %v", updated.Temperature)
	}
}

func TestCreateModel_MixtureRejectsMissingAggregator(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	form := url.Values{}
	form.Set("name", "Bad Mixture")
	form.Set("provider", "mixture")
	form.Set("mixture_enabled", "on")
	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "aggregator") {
		t.Fatalf("expected missing aggregator 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateModel_MixtureRejectsRecursiveAndDuplicateSlots(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agg := &models.LLMConfig{Name: "Aggregator", Provider: models.ProviderTest, Model: "agg"}
	ref := &models.LLMConfig{Name: "Reference", Provider: models.ProviderTest, Model: "ref"}
	recursive := &models.LLMConfig{Name: "Recursive", Provider: models.ProviderMixture, Model: "recursive", MixtureConfigJSON: `{"enabled":false,"aggregator":{"agent_config_id":"placeholder"}}`}
	for _, cfg := range []*models.LLMConfig{agg, ref, recursive} {
		if err := llmConfigRepo.Create(ctx, cfg); err != nil {
			t.Fatalf("create %s: %v", cfg.Name, err)
		}
	}
	cases := []struct {
		name string
		refs []string
		want string
	}{
		{name: "recursive", refs: []string{recursive.ID}, want: "mixture model"},
		{name: "duplicate", refs: []string{ref.ID, ref.ID}, want: "duplicate reference"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{}
			form.Set("name", "Bad Mixture "+tc.name)
			form.Set("provider", "mixture")
			form.Set("mixture_enabled", "on")
			form.Set("mixture_aggregator_id", agg.ID)
			for _, id := range tc.refs {
				form.Add("mixture_reference_ids", id)
			}
			req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("expected %q 400, got %d: %s", tc.want, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestCreateModel_MixtureRejectsNestedSlots(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	defaultModel, ok := models.DefaultModel(models.ProviderOpenAI)
	if !ok {
		t.Fatal("OpenAI catalog has no default model")
	}
	callable := &models.LLMConfig{Name: "Callable API", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, Model: defaultModel.ID}
	nestedAggregator := &models.LLMConfig{Name: "Nested aggregator", Provider: models.ProviderMixture, AuthMethod: models.AuthMethodAPIKey, Model: "gpt-5-codex"}
	nestedReference := &models.LLMConfig{Name: "Nested reference", Provider: models.ProviderMixture, AuthMethod: models.AuthMethodAPIKey, Model: "claude-sonnet"}
	for _, cfg := range []*models.LLMConfig{callable, nestedAggregator, nestedReference} {
		if err := llmConfigRepo.Create(ctx, cfg); err != nil {
			t.Fatalf("create %s: %v", cfg.Name, err)
		}
	}

	cases := []struct {
		name         string
		aggregatorID string
		refs         []string
		want         string
	}{
		{name: "unsupported aggregator", aggregatorID: nestedAggregator.ID, refs: []string{callable.ID}, want: "aggregator cannot use a mixture model"},
		{name: "unsupported reference", aggregatorID: callable.ID, refs: []string{nestedReference.ID}, want: "reference cannot use a mixture model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{}
			form.Set("name", "Bad Mixture "+tc.name)
			form.Set("provider", "mixture")
			form.Set("mixture_enabled", "on")
			form.Set("mixture_aggregator_id", tc.aggregatorID)
			for _, id := range tc.refs {
				form.Add("mixture_reference_ids", id)
			}
			req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("expected %q 400, got %d: %s", tc.want, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestDeleteModel_UsedByMixtureBlockedWithNames(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agg := &models.LLMConfig{Name: "Aggregator", Provider: models.ProviderTest, Model: "agg"}
	ref := &models.LLMConfig{Name: "Reference", Provider: models.ProviderTest, Model: "ref"}
	for _, cfg := range []*models.LLMConfig{agg, ref} {
		if err := llmConfigRepo.Create(ctx, cfg); err != nil {
			t.Fatalf("create %s: %v", cfg.Name, err)
		}
	}
	mixture := &models.LLMConfig{Name: "Research Mixture", Provider: models.ProviderMixture, Model: "default", MixtureConfigJSON: `{"enabled":true,"reference_models":[{"agent_config_id":"` + ref.ID + `"}],"aggregator":{"agent_config_id":"` + agg.ID + `"}}`}
	if err := llmConfigRepo.Create(ctx, mixture); err != nil {
		t.Fatalf("create mixture: %v", err)
	}
	req := httptest.NewRequest(http.MethodDelete, "/models/"+ref.ID, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Research Mixture") || !strings.Contains(rec.Body.String(), "Remove it from those mixtures") {
		t.Fatalf("expected mixture delete block, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateModel_OpenAICompatible(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "OpenRouter Nemotron")
	form.Set("provider", "openai_compatible_openrouter")
	form.Set("model", "nvidia/nemotron-3-ultra-550b-a55b:free")
	form.Set("api_key", "sk-or-test")
	form.Set("base_url", "https://openrouter.ai/api/v1/")
	form.Set("transport", "chat_completions")
	form.Set("preset_slug", "openrouter")
	form.Set("default_max_tokens", "16000")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}
	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "OpenRouter Nemotron" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Provider != models.ProviderOpenAICompatible || found.AuthMethod != models.AuthMethodAPIKey {
		t.Fatalf("provider/auth = %s/%s", found.Provider, found.AuthMethod)
	}
	if found.Model != "nvidia/nemotron-3-ultra-550b-a55b:free" {
		t.Fatalf("model = %q", found.Model)
	}
	if found.BaseURL != "https://openrouter.ai/api/v1/" || found.Transport != "chat_completions" || found.PresetSlug != "openrouter" || found.DefaultMaxTokens != 16000 {
		t.Fatalf("compatible fields not saved: %+v", found)
	}
}

func TestCreateModel_CustomOpenAICompatibleOAuthPersistsAdvancedAuthentication(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Signed Custom Model")
	form.Set("provider", "openai_compatible")
	form.Set("custom_auth_method", "oauth")
	form.Set("model", "premium")
	form.Set("base_url", "https://api.example.test/inference/v1")
	form.Set("models_url", "https://api.example.test/inference/v1/model/info")
	form.Set("transport", "chat_completions")
	form.Set("preset_slug", "custom")
	form.Set("oauth_authorize_url", "https://login.example.test/login")
	form.Set("oauth_token_url", "https://api.example.test/auth/token")
	form.Set("oauth_client_id", "client-id")
	form.Set("oauth_client_secret", "client-secret")
	form.Set("oauth_scopes", "openid profile")
	form.Set("custom_refresh_url", "https://api.example.test/auth/refresh")
	form.Set("custom_profile_url", "https://api.example.test/admin/profile")
	form.Set("custom_user_agent", "custom-client/1.0")
	form.Set("custom_signing_secret", "secret")
	form.Set("custom_authorization_mode", "auto")
	form.Set("custom_access_token_header", "X-Auth-Token")
	form.Set("custom_access_token_prefix", "Token ")
	form.Set("custom_profile_instance_path", "instances.0.instance_id")
	form.Set("custom_profile_team_path", "instances.0.teams.0.id")
	form.Set("custom_models_array_path", "data")
	form.Set("custom_model_id_field", "model_name")
	form.Set("custom_access_token_field", "token")
	form.Set("custom_refresh_token_field", "refresh_token")
	form.Set("custom_token_request_format", "json")
	form.Set("custom_callback_parameter", "redirect_uri")
	form.Set("custom_local_callback_host", "127.0.0.1")
	form.Set("custom_local_callback_path", "/provider-callback")
	form.Set("custom_standard_token_fields", "on")
	form.Set("custom_oauth_pkce", "on")
	form.Set("custom_static_headers_json", `{"X-Required-Header":"required-value"}`)
	form.Set("custom_authorization_parameters_json", `{"audience":"custom-api"}`)

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatal(err)
	}
	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "Signed Custom Model" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.AuthMethod != models.AuthMethodOAuth || found.ModelsURL != "https://api.example.test/inference/v1/model/info" {
		t.Fatalf("unexpected saved config: %#v", found)
	}
	cfg, err := llmcustomauth.ParseConfig(found.CustomAuthConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Enabled || cfg.UserAgent != "custom-client/1.0" || cfg.SigningSecret != "secret" || cfg.ModelIDField != "model_name" ||
		cfg.AccessTokenHeader != "X-Auth-Token" || cfg.AccessTokenPrefix != "Token " {
		t.Fatalf("unexpected custom auth config: %#v", cfg)
	}
	if !cfg.PKCE || !cfg.StandardTokenFields || cfg.CallbackParameter != "redirect_uri" ||
		cfg.LocalCallbackHost != "127.0.0.1" || cfg.LocalCallbackPath != "/provider-callback" ||
		cfg.StaticHeaders["X-Required-Header"] != "required-value" || cfg.AuthorizationParameters["audience"] != "custom-api" {
		t.Fatalf("generic OAuth fields not saved: %#v", cfg)
	}
	if found.OAuthClientID != "client-id" || found.OAuthClientSecret != "client-secret" || found.OAuthScopes != "openid profile" {
		t.Fatalf("OAuth client fields not saved: %#v", found)
	}

	editForm := url.Values{}
	editForm.Set("base_url", found.BaseURL)
	editForm.Set("models_url", found.ModelsURL)
	editForm.Set("transport", found.Transport)
	editForm.Set("preset_slug", found.PresetSlug)
	editForm.Set("custom_user_agent", cfg.UserAgent)
	editReq := httptest.NewRequest(http.MethodPost, "/models/"+found.ID, strings.NewReader(editForm.Encode()))
	editReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	editCtx := e.NewContext(editReq, httptest.NewRecorder())
	edited := *found
	if err := applyOpenAICompatibleForm(editCtx, &edited); err != nil {
		t.Fatal(err)
	}
	editedCfg, err := llmcustomauth.ParseConfig(edited.CustomAuthConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if editedCfg.StaticHeaders["X-Required-Header"] != "required-value" {
		t.Fatalf("blank edit erased saved static headers: %#v", editedCfg.StaticHeaders)
	}
	clearForm := url.Values{}
	clearForm.Set("base_url", found.BaseURL)
	clearForm.Set("models_url", found.ModelsURL)
	clearForm.Set("transport", found.Transport)
	clearForm.Set("preset_slug", found.PresetSlug)
	clearForm.Set("custom_clear_signing_secret", "on")
	clearReq := httptest.NewRequest(http.MethodPost, "/models/"+found.ID, strings.NewReader(clearForm.Encode()))
	clearReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	clearCtx := e.NewContext(clearReq, httptest.NewRecorder())
	if err := applyOpenAICompatibleForm(clearCtx, &edited); err != nil {
		t.Fatal(err)
	}
	clearedCfg, err := llmcustomauth.ParseConfig(edited.CustomAuthConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if clearedCfg.SigningSecret != "" {
		t.Fatal("explicit clear retained the signing secret")
	}
}

func TestCreateModel_CustomOAuthRejectsInvalidHeaderConfiguration(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	form := url.Values{
		"name":                       {"Invalid custom header"},
		"provider":                   {"openai_compatible"},
		"custom_auth_method":         {"oauth"},
		"model":                      {"premium"},
		"base_url":                   {"https://api.example.test/v1"},
		"preset_slug":                {"custom"},
		"transport":                  {"chat_completions"},
		"oauth_authorize_url":        {"https://login.example.test/authorize"},
		"oauth_token_url":            {"https://login.example.test/token"},
		"custom_access_token_header": {"Bad Header"},
	}
	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "valid HTTP header name") {
		t.Fatalf("unexpected response: %s", rec.Body.String())
	}
}

func TestCreateModel_CustomCompatibleRejectsInvalidRequestExtras(t *testing.T) {
	tests := []struct {
		name  string
		field string
		value string
	}{
		{name: "auth header name", field: "auth_header_name", value: "Bad Header"},
		{name: "auth header value", field: "auth_header_value_prefix", value: "Bearer\r\nX-Injected: true"},
		{name: "additional headers JSON", field: "extra_headers_json", value: `{"X-Required-Header":`},
		{name: "additional header value", field: "extra_headers_json", value: `{"X-Required-Header":"required\u000aX-Injected: true"}`},
		{name: "additional body JSON", field: "extra_body_json", value: `[{"metadata":"not an object"}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, e, _ := setupTestHandler(t)
			form := url.Values{
				"name":        {"Invalid compatible request extras"},
				"provider":    {"openai_compatible"},
				"model":       {"model"},
				"api_key":     {"secret"},
				"base_url":    {"https://api.example.test/v1"},
				"preset_slug": {"custom"},
				"transport":   {"chat_completions"},
				"temperature": {"0"},
			}
			form.Set(tt.field, tt.value)
			req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestApplyOpenAICompatibleFormPreservesAndClearsRequestExtras(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	agent := models.LLMConfig{
		Provider:         models.ProviderOpenAICompatible,
		AuthMethod:       models.AuthMethodAPIKey,
		APIKey:           "secret",
		ExtraHeadersJSON: `{"X-Required-Header":"required"}`,
		ExtraBodyJSON:    `{"provider_option":true}`,
	}
	form := url.Values{
		"base_url":                 {"https://api.example.test/v1"},
		"preset_slug":              {"custom"},
		"transport":                {"chat_completions"},
		"auth_header_name":         {"X-API-Key"},
		"auth_header_value_prefix": {""},
	}
	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := applyOpenAICompatibleForm(e.NewContext(req, httptest.NewRecorder()), &agent); err != nil {
		t.Fatal(err)
	}
	if agent.ExtraHeadersJSON != `{"X-Required-Header":"required"}` || agent.ExtraBodyJSON != `{"provider_option":true}` {
		t.Fatalf("blank edit erased saved request extras: headers=%q body=%q", agent.ExtraHeadersJSON, agent.ExtraBodyJSON)
	}
	if got := agent.GetAuthHeaderValuePrefix(); got != "" {
		t.Fatalf("raw API-key prefix = %q, want empty", got)
	}

	form.Set("clear_extra_headers", "on")
	form.Set("clear_extra_body", "on")
	req = httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := applyOpenAICompatibleForm(e.NewContext(req, httptest.NewRecorder()), &agent); err != nil {
		t.Fatal(err)
	}
	if agent.ExtraHeadersJSON != "" || agent.ExtraBodyJSON != "" {
		t.Fatalf("explicit clear retained request extras: headers=%q body=%q", agent.ExtraHeadersJSON, agent.ExtraBodyJSON)
	}

	agent.ExtraHeadersJSON = `{"X-Required-Header":"required"}`
	agent.ExtraBodyJSON = `{"provider_option":true}`
	form.Set("preset_slug", "openrouter")
	form.Set("extra_headers_json", `{"X-Required-Header":"required"}`)
	form.Set("extra_body_json", `{"provider_option":true}`)
	req = httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := applyOpenAICompatibleForm(e.NewContext(req, httptest.NewRecorder()), &agent); err != nil {
		t.Fatal(err)
	}
	if agent.AuthHeaderName != "" || agent.AuthHeaderValuePrefix != "" ||
		agent.ExtraHeadersJSON != "" || agent.ExtraBodyJSON != "" {
		t.Fatalf("preset switch retained custom request settings: %#v", agent)
	}
}

func TestUpdateCustomOAuthSecurityEndpointInvalidatesStoredCredentials(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	cfg := llmcustomauth.Config{
		Enabled:              true,
		RefreshURL:           "https://api.example.test/auth/refresh",
		ProfileURL:           "https://api.example.test/profile",
		AccessTokenField:     "token",
		RefreshTokenField:    "refresh_token",
		AuthorizationMode:    "auto",
		ModelsArrayPath:      "data",
		ModelIDField:         "model_name",
		CallbackParameter:    "callback_uri",
		TokenRequestFormat:   "json",
		RefreshRequestFormat: "json",
	}
	agent := &models.LLMConfig{
		Name:                 "Connected custom model",
		Provider:             models.ProviderOpenAICompatible,
		AuthMethod:           models.AuthMethodOAuth,
		Model:                "premium",
		BaseURL:              "https://api.example.test/inference/v1",
		ModelsURL:            "https://api.example.test/inference/v1/model/info",
		OAuthClientID:        "client-id",
		OAuthClientSecret:    "client-secret",
		OAuthAuthorizeURL:    "https://login.example.test/login",
		OAuthTokenURL:        "https://api.example.test/auth/token",
		OAuthScopes:          "openid profile",
		OAuthAccessToken:     "connected-access",
		OAuthRefreshToken:    "connected-refresh",
		OAuthExpiresAt:       time.Now().Add(time.Hour).UnixMilli(),
		OAuthAccountID:       "connected-account",
		OAuthNeedsReauth:     true,
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
		CustomAuthStateJSON:  `{"instance_id":"instance-1"}`,
	}
	if err := repo.Create(ctx, agent); err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"name":                          {agent.Name},
		"provider":                      {"openai_compatible"},
		"custom_auth_method":            {"oauth"},
		"model":                         {agent.Model},
		"base_url":                      {agent.BaseURL},
		"models_url":                    {"https://new-api.example.test/models"},
		"preset_slug":                   {"custom"},
		"transport":                     {"chat_completions"},
		"oauth_client_id":               {agent.OAuthClientID},
		"oauth_client_secret":           {agent.OAuthClientSecret},
		"oauth_authorize_url":           {agent.OAuthAuthorizeURL},
		"oauth_token_url":               {agent.OAuthTokenURL},
		"oauth_scopes":                  {agent.OAuthScopes},
		"custom_refresh_url":            {cfg.RefreshURL},
		"custom_profile_url":            {cfg.ProfileURL},
		"custom_access_token_field":     {"token"},
		"custom_refresh_token_field":    {"refresh_token"},
		"custom_token_request_format":   {"json"},
		"custom_refresh_request_format": {"json"},
		"custom_authorization_mode":     {"auto"},
		"custom_models_array_path":      {"data"},
		"custom_model_id_field":         {"model_name"},
		"custom_callback_parameter":     {"callback_uri"},
	}
	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}
	updated, err := repo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ModelsURL != "https://new-api.example.test/models" {
		t.Fatalf("models URL not updated: %q", updated.ModelsURL)
	}
	assertOAuthCredentialStateCleared(t, updated)
	if updated.OAuthClientID != "client-id" || updated.OAuthClientSecret != "client-secret" ||
		updated.OAuthAuthorizeURL != agent.OAuthAuthorizeURL || updated.OAuthTokenURL != agent.OAuthTokenURL ||
		updated.OAuthScopes != "openid profile" {
		t.Fatalf("security endpoint change cleared OAuth client configuration: %#v", updated)
	}
}

func TestCreateModel_OpenAICompatibleNewPresetPersistsExactFields(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Groq Llama")
	form.Set("provider", "openai_compatible_groq")
	form.Set("model", " llama-3.3-70b-versatile ")
	form.Set("api_key", "gsk-test")
	form.Set("base_url", "https://api.groq.com/openai/v1/")
	form.Set("transport", "chat_completions")
	form.Set("preset_slug", "groq")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}
	for i := range configs {
		if configs[i].Name == "Groq Llama" {
			if configs[i].Provider != models.ProviderOpenAICompatible || configs[i].AuthMethod != models.AuthMethodAPIKey {
				t.Fatalf("provider/auth = %s/%s", configs[i].Provider, configs[i].AuthMethod)
			}
			if configs[i].Model != "llama-3.3-70b-versatile" {
				t.Fatalf("model = %q", configs[i].Model)
			}
			if configs[i].BaseURL != "https://api.groq.com/openai/v1/" || configs[i].Transport != "chat_completions" || configs[i].PresetSlug != "groq" {
				t.Fatalf("compatible fields not saved: %+v", configs[i])
			}
			return
		}
	}
	t.Fatal("created model not found")
}

func TestCreateModel_ZAICodingPlanPersistsExactFields(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Z.AI Coding Plan")
	form.Set("provider", "openai_compatible_zai_coding_plan")
	form.Set("model", " glm-5.4 ")
	form.Set("api_key", "coding-plan-test-key")
	form.Set("base_url", "https://api.z.ai/api/coding/paas/v4")
	form.Set("transport", "chat_completions")
	form.Set("preset_slug", "zai_coding_plan")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}
	for i := range configs {
		if configs[i].Name == "Z.AI Coding Plan" {
			if configs[i].Provider != models.ProviderOpenAICompatible || configs[i].AuthMethod != models.AuthMethodAPIKey {
				t.Fatalf("provider/auth = %s/%s", configs[i].Provider, configs[i].AuthMethod)
			}
			if configs[i].APIKey != "coding-plan-test-key" {
				t.Fatal("API key was not preserved")
			}
			if configs[i].Model != "glm-5.4" {
				t.Fatalf("model = %q", configs[i].Model)
			}
			if configs[i].BaseURL != "https://api.z.ai/api/coding/paas/v4" || configs[i].Transport != "chat_completions" || configs[i].PresetSlug != "zai_coding_plan" {
				t.Fatalf("compatible fields not saved: %+v", configs[i])
			}
			return
		}
	}
	t.Fatal("created model not found")
}

func TestCreateModel_OpenAICompatibleRejectsInvalidBaseURL(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Bad Compatible")
	form.Set("provider", "openai_compatible")
	form.Set("model", "model")
	form.Set("api_key", "sk-test")
	form.Set("base_url", "ftp://example.com/v1")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateModel_OpenAICompatibleRejectsPublicHTTPBaseURL(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Public HTTP Compatible")
	form.Set("provider", "openai_compatible")
	form.Set("model", "model")
	form.Set("api_key", "sk-test")
	form.Set("base_url", "http://example.com/v1")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateModel_OpenAICompatibleAllowsPrivateBaseAndModelsURLs(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Private Models API")
	form.Set("provider", "openai_compatible")
	form.Set("model", "model")
	form.Set("base_url", "http://192.168.1.10:8000/v1")
	form.Set("models_url", "http://192.168.1.10:8000/models")
	form.Set("preset_slug", "custom")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 for private provider URLs, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateModel_OpenAICompatibleAllowsLocalHTTPBaseURL(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Local Compatible")
	form.Set("provider", "openai_compatible")
	form.Set("model", "local-model")
	form.Set("base_url", "http://127.0.0.1:8000/v1")
	form.Set("preset_slug", "vllm")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}
	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}
	for i := range configs {
		if configs[i].Name == "Local Compatible" {
			if configs[i].BaseURL != "http://127.0.0.1:8000/v1" {
				t.Fatalf("base_url = %q", configs[i].BaseURL)
			}
			return
		}
	}
	t.Fatal("created model not found")
}

func TestCreateModel_OpenAICompatibleRejectsPublicHTTPForLocalPreset(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	form := url.Values{
		"name":        {"Blocked Public HTTP"},
		"provider":    {"openai_compatible"},
		"model":       {"local-model"},
		"base_url":    {"http://8.8.8.8:8000/v1"},
		"preset_slug": {"vllm"},
	}
	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestModelMutations_HTMXReturnRefreshedList(t *testing.T) {
	_, e, llmConfigRepo, env := setupTestHandlerWithStores(t, teststores.WithIOCounting())
	statementCounter := env.IO
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	largePayload := strings.Repeat("large-edit-only-json", 4096)
	largeCustom := &models.LLMConfig{
		Name: "Large Custom Provider", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey,
		Model: "custom-model", APIKey: "secret-api-key", BaseURL: "https://example.com/v1/",
		Transport: "chat_completions", PresetSlug: "custom", ExtraHeadersJSON: `{"X-Secret":"value"}`,
		ExtraBodyJSON: largePayload, CustomAuthConfigJSON: `{"signing_secret":"secret"}`,
		CustomAuthStateJSON: `{"access":"secret"}`, MixtureConfigJSON: `{"large":"` + largePayload + `"}`,
	}
	if err := llmConfigRepo.Create(ctx, largeCustom); err != nil {
		t.Fatalf("create large custom provider: %v", err)
	}

	createForm := url.Values{
		"name":                {"Mutation Created Model"},
		"provider":            {"anthropic"},
		"anthropic_auth_type": {"api_key"},
		"model":               {"claude-sonnet-4-6"},
		"temperature":         {"0"},
		"model_max_workers":   {"2"},
	}
	statementCounter.Reset()
	statementCounter.SetEnabled(true)
	createReq := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(createForm.Encode()))
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	createReq.Header.Set("HX-Request", "true")
	createRec := httptest.NewRecorder()
	e.ServeHTTP(createRec, createReq)
	statementCounter.SetEnabled(false)
	assertRefreshedModelsResponse(t, createRec, "Add provider")
	require.Zero(t, statementCounter.Snapshot().ModelCardReads)
	require.Zero(t, statementCounter.Snapshot().ModelFullCatalogReads)
	assertNotContains(t, createRec, largePayload)
	assertNotContains(t, createRec, "secret-api-key")

	configs, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list models after create: %v", err)
	}
	var created *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "Mutation Created Model" {
			created = &configs[i]
			break
		}
	}
	if created == nil {
		t.Fatal("created model not found")
	}

	updateForm := url.Values{
		"name":                {"Mutation Updated Model"},
		"provider":            {"anthropic"},
		"anthropic_auth_type": {"api_key"},
		"model":               {"claude-sonnet-4-6"},
		"temperature":         {"0"},
		"model_max_workers":   {"3"},
	}
	statementCounter.Reset()
	statementCounter.SetEnabled(true)
	updateRec := htmxPut(e, "/models/"+created.ID, updateForm)
	statementCounter.SetEnabled(false)
	assertRefreshedModelsResponse(t, updateRec, "Add provider")
	require.Zero(t, statementCounter.Snapshot().ModelCardReads)
	require.Zero(t, statementCounter.Snapshot().ModelFullCatalogReads)
	assertNotContains(t, updateRec, largePayload)

	statementCounter.Reset()
	statementCounter.SetEnabled(true)
	deleteRec := htmxDelete(e, "/models/"+created.ID)
	statementCounter.SetEnabled(false)
	if deleteRec.Code != http.StatusOK {
		t.Fatalf("delete HTMX response code = %d, want %d: %s", deleteRec.Code, http.StatusOK, deleteRec.Body.String())
	}
	if body := deleteRec.Body.String(); !strings.Contains(body, "providers-container") || strings.Contains(body, "Mutation Updated Model") {
		t.Errorf("delete HTMX response did not contain the refreshed model list: %s", body)
	}
	require.Zero(t, statementCounter.Snapshot().ModelCardReads)
	require.Zero(t, statementCounter.Snapshot().ModelFullCatalogReads)
	assertNotContains(t, deleteRec, largePayload)

	details := htmxGet(e, "/models/"+largeCustom.ID+"/edit-details")
	assertCode(t, details, http.StatusOK)
	var payload modelEditDetails
	if err := json.Unmarshal(details.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.ExtraBodyJSON != largePayload || payload.ExtraHeadersJSON != largeCustom.ExtraHeadersJSON {
		t.Fatalf("edit details lost full custom provider fields: %#v", payload)
	}
}

func assertRefreshedModelsResponse(t *testing.T, rec *httptest.ResponseRecorder, expected ...string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("HTMX response code = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "providers-container") {
		t.Fatalf("HTMX response missing providers-container: %s", body)
	}
	for _, value := range expected {
		if !strings.Contains(body, value) {
			t.Errorf("HTMX response missing %q: %s", value, body)
		}
	}
}

func TestNormalizeBrowserModelFormNewOAuthConnectionDoesNotCopyExistingCredentials(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	form := url.Values{
		"name":                {"Fresh Anthropic account"},
		"provider":            {"anthropic"},
		"anthropic_auth_type": {"subscription"},
		"auth_method":         {"oauth"},
		"oauth_connection_id": {"new"},
		"model":               {"claude-sonnet-4-6"},
	}
	req := httptest.NewRequest(http.MethodPost, "/models/id", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	agent := &models.LLMConfig{
		ID:                  "id",
		OAuthConnectionID:   "existing-connection",
		OAuthConnectionName: "Existing account",
		OAuthAccessToken:    "existing-access",
		OAuthRefreshToken:   "existing-refresh",
		OAuthExpiresAt:      time.Now().Add(time.Hour).UnixMilli(),
		OAuthAccountID:      "existing-account",
		OAuthNeedsReauth:    true,
		CustomAuthStateJSON: `{"instance_id":"instance-1"}`,
		OAuthConfigRevision: 7,
	}
	if err := h.normalizeBrowserModelForm(context.Background(), e.NewContext(req, httptest.NewRecorder()), agent, modelFormOptions{mode: modelFormUpdate}); err != nil {
		t.Fatal(err)
	}
	assertOAuthCredentialStateCleared(t, agent)
	if agent.OAuthConnectionID != "" || agent.OAuthConnectionName != "" || agent.OAuthConfigRevision != 0 {
		t.Fatalf("new OAuth connection retained existing account linkage state: %#v", agent)
	}
}

func TestModelWorkerLimitSave(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	ctx := testOrgContext(t)
	require.NoError(t, h.workerRepo.SetMaxWorkers(ctx, 2))
	form := url.Values{"name": {"Worker limit"}, "provider": {"anthropic"}, "anthropic_auth_type": {"api_key"}, "model": {"claude-sonnet-4-6"}, "model_max_workers": {"10"}}
	before, err := repo.List(ctx)
	require.NoError(t, err)
	rec := postForm(e, "/models", form)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Header().Get("HX-Trigger"), "global worker limit of 2")
	form.Set("model_max_workers", "2")
	form.Set("worker_timeout", "9223372037")
	rec = postForm(e, "/models", form)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "worker timeout")
	after, err := repo.List(ctx)
	require.NoError(t, err)
	require.Len(t, after, len(before))
	require.NoError(t, h.validateModelWorkerLimit(ctx, 0))
	require.NoError(t, h.validateModelWorkerLimit(ctx, 2))
}

func TestNormalizeBrowserModelFormCommonWorkerAndCheckboxSettings(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	require.NoError(t, h.workerRepo.SetMaxWorkers(t.Context(), 0))
	createForm := url.Values{
		"name":                {"Worker Create"},
		"provider":            {"anthropic"},
		"anthropic_auth_type": {"api_key"},
		"model":               {"claude-sonnet-4-6"},
		"temperature":         {"0.2"},
		"model_max_workers":   {"99"},
		"worker_timeout":      {"-5"},
		"is_default":          {"on"},
		"auto_start_tasks":    {"on"},
	}
	createReq := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(createForm.Encode()))
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	created := &models.LLMConfig{}
	if err := h.normalizeBrowserModelForm(context.Background(), e.NewContext(createReq, httptest.NewRecorder()), created, modelFormOptions{mode: modelFormCreate}); err != nil {
		t.Fatal(err)
	}
	if created.MaxWorkers != 99 || created.WorkerTimeout != 0 || !created.IsDefault || !created.AutoStartTasks || created.Temperature != 0.2 {
		t.Fatalf("create normalization mismatch: %#v", created)
	}

	updateForm := url.Values{
		"name":                {"Worker Update"},
		"provider":            {"anthropic"},
		"anthropic_auth_type": {"api_key"},
		"model":               {"claude-sonnet-4-6"},
		"temperature":         {"not-a-number"},
		"model_max_workers":   {"not-a-number"},
		"worker_timeout":      {"25"},
	}
	updateReq := httptest.NewRequest(http.MethodPost, "/models/id", strings.NewReader(updateForm.Encode()))
	updateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	updated := &models.LLMConfig{Temperature: 0.7, MaxWorkers: 4, WorkerTimeout: 12, IsDefault: true, AutoStartTasks: true}
	if err := h.normalizeBrowserModelForm(context.Background(), e.NewContext(updateReq, httptest.NewRecorder()), updated, modelFormOptions{mode: modelFormUpdate}); err != nil {
		t.Fatal(err)
	}
	if updated.Temperature != 0.7 || updated.MaxWorkers != 4 || updated.WorkerTimeout != 25 || updated.IsDefault || updated.AutoStartTasks {
		t.Fatalf("update normalization mismatch: %#v", updated)
	}
}

func TestCreateModel_SubscriptionUnsupportedAuthNormalizesOAuth(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "My unsupported auth Model")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "subscription")
	form.Set("auth_method", "unsupported")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "My unsupported auth Model" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Provider != models.ProviderAnthropic {
		t.Errorf("provider = %q, want %q", found.Provider, models.ProviderAnthropic)
	}
	if found.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q", found.AuthMethod, models.AuthMethodOAuth)
	}
}

func TestCreateModel_SelectsExistingSharedOAuthAccount(t *testing.T) {
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic} {
		t.Run(string(provider), func(t *testing.T) {
			model := "claude-sonnet-4-6"
			if provider == models.ProviderOpenAI {
				model = "gpt-6-astra"
			}
			_, e, repo := setupTestHandler(t)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			existing := &models.LLMConfig{
				Name:              string(provider) + " existing account",
				Provider:          provider,
				Model:             model,
				AuthMethod:        models.AuthMethodOAuth,
				OAuthAccessToken:  "existing-access",
				OAuthRefreshToken: "existing-refresh",
				OAuthExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
			}
			if err := repo.Create(ctx, existing); err != nil {
				t.Fatalf("create existing OAuth model: %v", err)
			}

			form := url.Values{}
			form.Set("name", string(provider)+" linked model")
			form.Set("provider", string(provider))
			form.Set("auth_method", "oauth")
			form.Set("oauth_connection_id", existing.OAuthConnectionID)
			form.Set("model", model)
			if provider == models.ProviderAnthropic {
				form.Set("anthropic_auth_type", "subscription")
			} else {
				form.Set("openai_auth_type", "oauth")
			}

			req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("create linked model status = %d, body=%s", rec.Code, rec.Body.String())
			}

			configs, err := repo.List(ctx)
			if err != nil {
				t.Fatalf("list models: %v", err)
			}
			var linked *models.LLMConfig
			for i := range configs {
				if configs[i].Name == string(provider)+" linked model" {
					linked = &configs[i]
					break
				}
			}
			if linked == nil {
				t.Fatal("linked model not found")
			}
			if linked.OAuthConnectionID != existing.OAuthConnectionID || linked.OAuthAccessToken != "existing-access" || linked.OAuthRefreshToken != "existing-refresh" {
				t.Fatalf("model did not use selected OAuth account: %#v", linked)
			}
		})
	}
}

func TestUpdateModel_SelectsExistingSharedOAuthAccount(t *testing.T) {
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic} {
		t.Run(string(provider), func(t *testing.T) {
			model := "claude-sonnet-4-6"
			if provider == models.ProviderOpenAI {
				model = "gpt-6-astra"
			}
			_, e, repo := setupTestHandler(t)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			healthy := &models.LLMConfig{
				Name:              string(provider) + " healthy account",
				Provider:          provider,
				Model:             model,
				AuthMethod:        models.AuthMethodOAuth,
				OAuthAccessToken:  "healthy-access",
				OAuthRefreshToken: "healthy-refresh",
				OAuthExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
			}
			legacy := &models.LLMConfig{
				Name:              string(provider) + " legacy private model",
				Provider:          provider,
				Model:             model,
				AuthMethod:        models.AuthMethodOAuth,
				OAuthAccessToken:  "stale-access",
				OAuthRefreshToken: "stale-refresh",
				OAuthNeedsReauth:  true,
			}
			for _, cfg := range []*models.LLMConfig{healthy, legacy} {
				if err := repo.Create(ctx, cfg); err != nil {
					t.Fatalf("create %s: %v", cfg.Name, err)
				}
			}

			form := url.Values{}
			form.Set("name", legacy.Name)
			form.Set("provider", string(provider))
			form.Set("auth_method", "oauth")
			form.Set("oauth_connection_id", healthy.OAuthConnectionID)
			form.Set("model", legacy.Model)
			if provider == models.ProviderAnthropic {
				form.Set("anthropic_auth_type", "oauth")
			} else {
				form.Set("openai_auth_type", "oauth")
			}

			req := httptest.NewRequest(http.MethodPut, "/models/"+legacy.ID, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("update linked model status = %d, body=%s", rec.Code, rec.Body.String())
			}

			linked, err := repo.GetByID(ctx, legacy.ID)
			if err != nil {
				t.Fatalf("load linked model: %v", err)
			}
			if linked.OAuthConnectionID != healthy.OAuthConnectionID || linked.OAuthAccessToken != "healthy-access" || linked.OAuthRefreshToken != "healthy-refresh" || linked.OAuthNeedsReauth {
				t.Fatalf("legacy model did not use selected healthy OAuth account: %#v", linked)
			}
			reloadedHealthy, err := repo.GetByID(ctx, healthy.ID)
			if err != nil {
				t.Fatalf("reload healthy model: %v", err)
			}
			if reloadedHealthy.OAuthAccessToken != "healthy-access" || reloadedHealthy.OAuthRefreshToken != "healthy-refresh" || reloadedHealthy.OAuthNeedsReauth {
				t.Fatalf("selected healthy OAuth account changed: %#v", reloadedHealthy)
			}
		})
	}
}

func TestCreateModel_SubscriptionOAuth(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "My OAuth Model")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "subscription")
	form.Set("auth_method", "oauth")
	form.Set("model", "claude-opus-4-6")
	form.Set("max_tokens", "8192")
	form.Set("temperature", "0.5")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "My OAuth Model" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Provider != models.ProviderAnthropic {
		t.Errorf("provider = %q, want %q", found.Provider, models.ProviderAnthropic)
	}
	if found.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q", found.AuthMethod, models.AuthMethodOAuth)
	}
}

func TestCreateModel_Ollama(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "My Ollama Model")
	form.Set("provider", "ollama")
	form.Set("model", "llama3.1")
	form.Set("max_tokens", "2048")
	form.Set("temperature", "0.7")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "My Ollama Model" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Provider != models.ProviderOllama {
		t.Errorf("provider = %q, want %q", found.Provider, models.ProviderOllama)
	}
}

func TestCreateModel_OllamaWithBaseURL(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Remote Ollama")
	form.Set("provider", "ollama")
	form.Set("model", "llama3.1:8b")
	form.Set("ollama_base_url", "http://192.168.1.100:11434")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0.5")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "Remote Ollama" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Provider != models.ProviderOllama {
		t.Errorf("provider = %q, want %q", found.Provider, models.ProviderOllama)
	}
	if found.OllamaBaseURL != "http://192.168.1.100:11434" {
		t.Errorf("ollama_base_url = %q, want %q", found.OllamaBaseURL, "http://192.168.1.100:11434")
	}
	if found.Model != "llama3.1:8b" {
		t.Errorf("model = %q, want %q", found.Model, "llama3.1:8b")
	}
}

func TestCreateModel_OllamaWithCustomModel(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Custom Ollama Model")
	form.Set("provider", "ollama")
	form.Set("model", "llama3.1:8b")
	form.Set("ollama_custom_model", "my-fine-tuned:latest")
	form.Set("max_tokens", "2048")
	form.Set("temperature", "0.3")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "Custom Ollama Model" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	// Custom model name should override the dropdown selection
	if found.Model != "my-fine-tuned:latest" {
		t.Errorf("model = %q, want %q", found.Model, "my-fine-tuned:latest")
	}
}

func TestCreateModel_WithExistingModelConfigIDUpdatesAnthropicOAuthInPlace(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:              "Claude Opus 4.8",
		Provider:          models.ProviderAnthropic,
		Model:             "claude-opus-4-8",
		ReasoningEffort:   "low",
		AuthMethod:        models.AuthMethodOAuth,
		Temperature:       0,
		OAuthAccessToken:  "expired-access-token",
		OAuthRefreshToken: "refresh-token",
		OAuthExpiresAt:    time.Now().Add(-time.Hour).UnixMilli(),
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	before, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list before: %v", err)
	}

	form := url.Values{}
	form.Set("model_config_id", agent.ID)
	form.Set("name", "Claude Opus 4.8")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "oauth")
	form.Set("auth_method", "oauth")
	form.Set("model", "claude-opus-4-8")
	form.Set("reasoning_effort", "high")
	form.Set("temperature", "0")

	// Simulate the duplicated-card failure mode: the reusable edit form submits to
	// the create route while carrying the existing config ID.
	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	after, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list after: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("expected edit to update existing model count %d, got %d", len(before), len(after))
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get updated: %v", err)
	}
	if updated == nil {
		t.Fatal("updated model not found")
	}
	if updated.ReasoningEffort != "high" {
		t.Fatalf("reasoning_effort = %q, want high", updated.ReasoningEffort)
	}
	if updated.OAuthAccessToken != "expired-access-token" || updated.OAuthRefreshToken != "refresh-token" || updated.OAuthExpiresAt != agent.OAuthExpiresAt {
		t.Fatalf("expected OAuth token state preserved, got access=%q refresh=%q expires=%d", updated.OAuthAccessToken, updated.OAuthRefreshToken, updated.OAuthExpiresAt)
	}
	if updated.AuthMethod != models.AuthMethodOAuth || updated.Provider != models.ProviderAnthropic {
		t.Fatalf("provider/auth = %s/%s, want anthropic/oauth", updated.Provider, updated.AuthMethod)
	}
}

func TestUpdateModel_SwitchAnthropicOAuthToOpenAIOAuthClearsStaleOAuthState(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:              "Claude OAuth",
		Provider:          models.ProviderAnthropic,
		Model:             "claude-opus-4-8",
		AuthMethod:        models.AuthMethodOAuth,
		OAuthAccessToken:  "anthropic-access-token",
		OAuthRefreshToken: "anthropic-refresh-token",
		OAuthExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		OAuthAccountID:    "anthropic-account",
		OAuthClientID:     "stale-client-id",
		OAuthClientSecret: "stale-client-secret",
		OAuthAuthorizeURL: "https://stale.example/authorize",
		OAuthTokenURL:     "https://stale.example/token",
		OAuthScopes:       "stale-scope",
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}
	before, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list before: %v", err)
	}

	form := url.Values{}
	form.Set("name", "OpenAI OAuth")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "subscription")
	form.Set("auth_method", "oauth")
	form.Set("model", "gpt-5.6-sol")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	after, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list after: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("expected provider switch to update existing model count %d, got %d", len(before), len(after))
	}
	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.Provider != models.ProviderOpenAI || updated.AuthMethod != models.AuthMethodOAuth {
		t.Fatalf("provider/auth = %s/%s, want openai/oauth", updated.Provider, updated.AuthMethod)
	}
	if updated.OAuthAccessToken != "" || updated.OAuthRefreshToken != "" || updated.OAuthExpiresAt != 0 || updated.OAuthAccountID != "" {
		t.Fatalf("expected OAuth tokens/account cleared on provider switch, got access=%q refresh=%q expires=%d account=%q", updated.OAuthAccessToken, updated.OAuthRefreshToken, updated.OAuthExpiresAt, updated.OAuthAccountID)
	}
	if updated.OAuthClientID != "" || updated.OAuthClientSecret != "" || updated.OAuthAuthorizeURL != "" || updated.OAuthTokenURL != "" || updated.OAuthScopes != "" {
		t.Fatalf("expected stale OAuth client fields cleared on provider switch, got client_id=%q authorize=%q token=%q scopes=%q", updated.OAuthClientID, updated.OAuthAuthorizeURL, updated.OAuthTokenURL, updated.OAuthScopes)
	}
}

func TestUpdateModel_SwitchOpenAIOAuthToAnthropicOAuthClearsStaleOAuthState(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:              "OpenAI OAuth",
		Provider:          models.ProviderOpenAI,
		Model:             "gpt-5.6-sol",
		AuthMethod:        models.AuthMethodOAuth,
		OAuthAccessToken:  "openai-access-token",
		OAuthRefreshToken: "openai-refresh-token",
		OAuthExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		OAuthAccountID:    "openai-account",
		OAuthClientID:     "openai-client-id",
		OAuthClientSecret: "openai-client-secret",
		OAuthAuthorizeURL: "https://openai.example/authorize",
		OAuthTokenURL:     "https://openai.example/token",
		OAuthScopes:       "openid profile",
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}
	before, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list before: %v", err)
	}

	form := url.Values{}
	form.Set("name", "Claude OAuth")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "subscription")
	form.Set("auth_method", "oauth")
	form.Set("model", "claude-opus-4-8")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	after, err := llmConfigRepo.List(ctx)
	if err != nil {
		t.Fatalf("list after: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("expected provider switch to update existing model count %d, got %d", len(before), len(after))
	}
	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.Provider != models.ProviderAnthropic || updated.AuthMethod != models.AuthMethodOAuth {
		t.Fatalf("provider/auth = %s/%s, want anthropic/oauth", updated.Provider, updated.AuthMethod)
	}
	if updated.OAuthAccessToken != "" || updated.OAuthRefreshToken != "" || updated.OAuthExpiresAt != 0 || updated.OAuthAccountID != "" {
		t.Fatalf("expected OAuth tokens/account cleared on provider switch, got access=%q refresh=%q expires=%d account=%q", updated.OAuthAccessToken, updated.OAuthRefreshToken, updated.OAuthExpiresAt, updated.OAuthAccountID)
	}
	if updated.OAuthClientID != "" || updated.OAuthClientSecret != "" || updated.OAuthAuthorizeURL != "" || updated.OAuthTokenURL != "" || updated.OAuthScopes != "" {
		t.Fatalf("expected OpenAI OAuth client fields cleared on Anthropic switch, got client_id=%q authorize=%q token=%q scopes=%q", updated.OAuthClientID, updated.OAuthAuthorizeURL, updated.OAuthTokenURL, updated.OAuthScopes)
	}
}

func TestUpdateModel_SwitchToOpenAICompatibleBlankAPIKeyClearsStaleCredential(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:       "OpenAI API Key",
		Provider:   models.ProviderOpenAI,
		AuthMethod: models.AuthMethodAPIKey,
		Model:      "gpt-5.4",
		APIKey:     "sk-openai-old",
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	form := url.Values{}
	form.Set("name", "Local Compatible")
	form.Set("provider", "openai_compatible")
	form.Set("model", "local-model")
	form.Set("api_key", "")
	form.Set("base_url", "http://127.0.0.1:8000/v1")
	form.Set("preset_slug", "vllm")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.Provider != models.ProviderOpenAICompatible || updated.AuthMethod != models.AuthMethodAPIKey {
		t.Fatalf("provider/auth = %s/%s", updated.Provider, updated.AuthMethod)
	}
	if updated.APIKey != "" {
		t.Fatalf("expected stale API key cleared on provider switch, got %q", updated.APIKey)
	}
	if updated.BaseURL != "http://127.0.0.1:8000/v1" {
		t.Fatalf("base_url = %q", updated.BaseURL)
	}
}

func TestUpdateModel_SwitchCustomOAuthToAPIKeyClearsOAuthSecrets(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	cfg := llmcustomauth.Config{
		Enabled:           true,
		SigningSecret:     "signing-secret",
		StaticHeaders:     map[string]string{"X-Required-Header": "required"},
		TokenHeaders:      map[string]string{"X-Token-Secret": "token-secret"},
		RefreshHeaders:    map[string]string{"X-Refresh-Secret": "refresh-secret"},
		RefreshParameters: map[string]string{"refresh_secret": "secret"},
	}
	agent := &models.LLMConfig{
		Name:                 "Custom OAuth",
		Provider:             models.ProviderOpenAICompatible,
		AuthMethod:           models.AuthMethodOAuth,
		Model:                "model",
		BaseURL:              "https://api.example.test/v1",
		APIKey:               "",
		OAuthAccessToken:     "access-token",
		OAuthRefreshToken:    "refresh-token",
		OAuthExpiresAt:       time.Now().Add(time.Hour).UnixMilli(),
		OAuthAccountID:       "account-id",
		OAuthNeedsReauth:     true,
		OAuthClientID:        "client-id",
		OAuthClientSecret:    "client-secret",
		OAuthAuthorizeURL:    "https://login.example.test/authorize",
		OAuthTokenURL:        "https://login.example.test/token",
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
		CustomAuthStateJSON:  `{"instance_id":"instance-1"}`,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatal(err)
	}

	form := url.Values{
		"name":               {"Custom API key"},
		"provider":           {"openai_compatible"},
		"custom_auth_method": {"api_key"},
		"model":              {"model"},
		"api_key":            {"new-api-key"},
		"base_url":           {"https://api.example.test/v1"},
		"preset_slug":        {"custom"},
		"transport":          {"chat_completions"},
		"temperature":        {"0"},
	}
	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.AuthMethod != models.AuthMethodAPIKey || updated.APIKey != "new-api-key" {
		t.Fatalf("unexpected updated credentials: auth=%s api_key=%q", updated.AuthMethod, updated.APIKey)
	}
	assertOAuthCredentialStateCleared(t, updated)
	if updated.OAuthClientID != "" || updated.OAuthClientSecret != "" ||
		updated.OAuthAuthorizeURL != "" || updated.OAuthTokenURL != "" || updated.OAuthScopes != "" {
		t.Fatalf("OAuth client configuration survived auth-mode switch: %#v", updated)
	}
	updatedCfg, err := llmcustomauth.ParseConfig(updated.CustomAuthConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if updatedCfg.SigningSecret != "" || len(updatedCfg.StaticHeaders) != 0 ||
		len(updatedCfg.TokenHeaders) != 0 || len(updatedCfg.RefreshHeaders) != 0 ||
		len(updatedCfg.RefreshParameters) != 0 {
		t.Fatalf("OAuth-only secrets survived auth-mode switch: %#v", updatedCfg)
	}
}

func TestUpdateModel_CustomOAuthEmptyDisplayedValuesClearSavedSecrets(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	cfg := llmcustomauth.Config{
		Enabled:           true,
		SigningSecret:     "signing-secret",
		StaticHeaders:     map[string]string{"X-Required": "static-secret"},
		TokenHeaders:      map[string]string{"X-Token": "token-secret"},
		RefreshHeaders:    map[string]string{"X-Refresh": "refresh-secret"},
		RefreshParameters: map[string]string{"audience": "saved-audience"},
	}
	agent := &models.LLMConfig{
		Name:                 "Custom OAuth",
		Provider:             models.ProviderOpenAICompatible,
		AuthMethod:           models.AuthMethodOAuth,
		Model:                "custom-model",
		BaseURL:              "https://api.example.test/v1",
		PresetSlug:           "custom",
		OAuthClientID:        "client-id",
		OAuthClientSecret:    "client-secret",
		OAuthAuthorizeURL:    "https://login.example.test/authorize",
		OAuthTokenURL:        "https://login.example.test/token",
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatal(err)
	}

	form := url.Values{
		"name":                                 {"Custom OAuth"},
		"provider":                             {"openai_compatible"},
		"custom_auth_method":                   {"oauth"},
		"model":                                {"custom-model"},
		"base_url":                             {"https://api.example.test/v1"},
		"preset_slug":                          {"custom"},
		"transport":                            {"chat_completions"},
		"oauth_authorize_url":                  {"https://login.example.test/authorize"},
		"oauth_token_url":                      {"https://login.example.test/token"},
		"oauth_client_id":                      {"client-id"},
		"oauth_client_secret":                  {""},
		"custom_signing_secret":                {""},
		"custom_static_headers_json":           {""},
		"custom_token_headers_json":            {""},
		"custom_refresh_headers_json":          {""},
		"custom_refresh_parameters_json":       {""},
		"custom_authorization_parameters_json": {""},
		"temperature":                          {"0"},
	}
	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.OAuthClientSecret != "" {
		t.Fatalf("empty displayed client secret did not clear saved value: %q", updated.OAuthClientSecret)
	}
	updatedCfg, err := llmcustomauth.ParseConfig(updated.CustomAuthConfigJSON)
	if err != nil {
		t.Fatal(err)
	}
	if updatedCfg.SigningSecret != "" || len(updatedCfg.StaticHeaders) != 0 ||
		len(updatedCfg.TokenHeaders) != 0 || len(updatedCfg.RefreshHeaders) != 0 ||
		len(updatedCfg.RefreshParameters) != 0 {
		t.Fatalf("empty displayed custom OAuth values did not clear saved values: %#v", updatedCfg)
	}
}

func TestUpdateModel_SwitchProviderWithoutAPIKeyFieldClearsStaleCredential(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:       "OpenAI API Key",
		Provider:   models.ProviderOpenAI,
		AuthMethod: models.AuthMethodAPIKey,
		Model:      "gpt-5.4",
		APIKey:     "sk-openai-old",
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	form := url.Values{}
	form.Set("name", "Local Compatible")
	form.Set("provider", "openai_compatible")
	form.Set("model", "local-model")
	form.Set("base_url", "http://127.0.0.1:8000/v1")
	form.Set("preset_slug", "vllm")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.APIKey != "" {
		t.Fatalf("expected stale API key cleared when key field omitted on provider switch, got %q", updated.APIKey)
	}
}

func TestUpdateModel_SwitchAwayFromOpenAICompatibleClearsEndpointFields(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:       "Compatible",
		Provider:   models.ProviderOpenAICompatible,
		AuthMethod: models.AuthMethodAPIKey,
		Model:      "provider/model",
		APIKey:     "sk-old",
		BaseURL:    "https://openrouter.ai/api/v1/",
		Transport:  "chat_completions",
		PresetSlug: "openrouter",
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	form := url.Values{}
	form.Set("name", "Compatible")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "api_key")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("api_key", "sk-ant-new")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.Provider != models.ProviderAnthropic {
		t.Fatalf("provider = %q", updated.Provider)
	}
	if updated.BaseURL != "" || updated.Transport != "" || updated.PresetSlug != "" {
		t.Fatalf("expected compatible fields cleared, got %+v", updated)
	}
}

func TestUpdateModel_OllamaOfflineHost(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	agent := &models.LLMConfig{Name: "Offline Ollama", Provider: models.ProviderOllama, Model: "llama3.1:8b", OllamaBaseURL: "http://offline.invalid:11434"}
	if err := repo.Create(ctx, agent); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"provider": {"ollama"}, "name": {agent.Name}, "model": {"mistral:7b"}, "ollama_base_url": {agent.OllamaBaseURL}}
	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update returned %d: %s", rec.Code, rec.Body.String())
	}
	saved, err := repo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Model != "mistral:7b" || saved.OllamaBaseURL != agent.OllamaBaseURL {
		t.Fatalf("unexpected saved model %q or URL %q", saved.Model, saved.OllamaBaseURL)
	}
}

func TestUpdateModel_OllamaBaseURL(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:          "Update Ollama Test",
		Provider:      models.ProviderOllama,
		Model:         "llama3.1:8b",
		OllamaBaseURL: "http://localhost:11434",
		MaxTokens:     2048,
		IsDefault:     true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	form := url.Values{}
	form.Set("name", "Update Ollama Test")
	form.Set("provider", "ollama")
	form.Set("model", "mistral:7b")
	form.Set("ollama_base_url", "http://192.168.1.101:11434")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0.8")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.OllamaBaseURL != "http://192.168.1.101:11434" {
		t.Errorf("ollama_base_url = %q, want %q", updated.OllamaBaseURL, "http://192.168.1.101:11434")
	}
	if updated.Model != "mistral:7b" {
		t.Errorf("model = %q, want %q", updated.Model, "mistral:7b")
	}
}

func TestUpdateModel_SwitchFromAPIKeyToSubscription(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create an Anthropic API key model
	agent := &models.LLMConfig{
		Name:      "Switch Test",
		Provider:  models.ProviderAnthropic,
		Model:     "claude-sonnet-4-6",
		APIKey:    "sk-ant-old-key",
		MaxTokens: 4096,
		IsDefault: true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}
	_ = h // silence unused

	// Update to subscription + OAuth
	form := url.Values{}
	form.Set("name", "Switch Test")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "subscription")
	form.Set("auth_method", "oauth")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.Provider != models.ProviderAnthropic {
		t.Errorf("provider = %q, want %q", updated.Provider, models.ProviderAnthropic)
	}
	if updated.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q", updated.AuthMethod, models.AuthMethodOAuth)
	}
}

func TestUpdateModel_ChangeAuthMethod_OAuthUnsupportedAuthFormNormalizesOAuth(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a Claude Max model with OAuth auth method
	agent := &models.LLMConfig{
		Name:       "Sonnet OAuth",
		Provider:   models.ProviderAnthropic,
		Model:      "claude-sonnet-4-6",
		AuthMethod: models.AuthMethodOAuth,
		MaxTokens:  4096,
		IsDefault:  true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	// Update: a stale unsupported auth value from a subscription form normalizes back to OAuth.
	form := url.Values{}
	form.Set("name", "Sonnet OAuth")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "subscription")
	form.Set("auth_method", "unsupported")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.Provider != models.ProviderAnthropic {
		t.Errorf("provider = %q, want %q", updated.Provider, models.ProviderAnthropic)
	}
	if updated.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q", updated.AuthMethod, models.AuthMethodOAuth)
	}
}

func TestUpdateModel_OpenAIOAuthPreservesStoredConfigWhenFormOmitsFields(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:              "OpenAI OAuth Preserve",
		Provider:          models.ProviderOpenAI,
		Model:             "gpt-5.6-sol",
		AuthMethod:        models.AuthMethodOAuth,
		MaxTokens:         4096,
		IsDefault:         true,
		OAuthAccessToken:  "openai-access-token",
		OAuthRefreshToken: "openai-refresh-token",
		OAuthExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		OAuthAccountID:    "openai-account",
		OAuthClientID:     "client-id-1",
		OAuthClientSecret: "client-secret-1",
		OAuthAuthorizeURL: "https://example.com/oauth/authorize",
		OAuthTokenURL:     "https://example.com/oauth/token",
		OAuthScopes:       "openid profile",
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	// Simulate models modal update where OpenAI OAuth config fields are not present.
	form := url.Values{}
	form.Set("name", "OpenAI OAuth Preserve")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "subscription")
	form.Set("auth_method", "oauth")
	form.Set("model", "gpt-5.6-sol")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.OAuthAccessToken != "openai-access-token" || updated.OAuthRefreshToken != "openai-refresh-token" || updated.OAuthExpiresAt != agent.OAuthExpiresAt || updated.OAuthAccountID != "openai-account" {
		t.Fatalf("expected OAuth token state preserved, got access=%q refresh=%q expires=%d account=%q", updated.OAuthAccessToken, updated.OAuthRefreshToken, updated.OAuthExpiresAt, updated.OAuthAccountID)
	}
	if updated.OAuthClientID != "client-id-1" {
		t.Errorf("oauth_client_id = %q, want %q", updated.OAuthClientID, "client-id-1")
	}
	if updated.OAuthClientSecret != "client-secret-1" {
		t.Errorf("oauth_client_secret = %q, want %q", updated.OAuthClientSecret, "client-secret-1")
	}
	if updated.OAuthAuthorizeURL != "https://example.com/oauth/authorize" {
		t.Errorf("oauth_authorize_url = %q, want %q", updated.OAuthAuthorizeURL, "https://example.com/oauth/authorize")
	}
	if updated.OAuthTokenURL != "https://example.com/oauth/token" {
		t.Errorf("oauth_token_url = %q, want %q", updated.OAuthTokenURL, "https://example.com/oauth/token")
	}
	if updated.OAuthScopes != "openid profile" {
		t.Errorf("oauth_scopes = %q, want %q", updated.OAuthScopes, "openid profile")
	}
}

// TestUpdateModel_DuplicateAuthMethodFormFields reproduces the scenario where
// two <select> elements with name="auth_method" exist in the form (one for Anthropic,
// one for OpenAI). When both are enabled, the browser sends both values and Go's
// FormValue returns the first one. The UI prevents this via toggleProviderFields(),
// which disables the inactive provider's select so only the active provider's value
// is submitted. The handler also defaults to OAuth (not unsupported auth) when auth_method is
// absent or unrecognized for OAuth auth types, providing an additional safety net.
func TestUpdateModel_DuplicateAuthMethodFormFields(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:       "Dup Auth Test",
		Provider:   models.ProviderAnthropic,
		Model:      "claude-sonnet-4-6",
		AuthMethod: models.AuthMethodOAuth,
		MaxTokens:  4096,
		IsDefault:  true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	// Simulate the browser bug: two auth_method values sent.
	// The hidden OpenAI select sends "unsupported" first, then the Anthropic select sends "oauth".
	// Go's FormValue returns the first value, so without the JS fix,
	// the server receives "unsupported" instead of "oauth".
	form := url.Values{
		"name":                {"Dup Auth Test"},
		"provider":            {"anthropic"},
		"anthropic_auth_type": {"subscription"},
		"model":               {"claude-sonnet-4-6"},
		"max_tokens":          {"4096"},
		"temperature":         {"0"},
		"auth_method":         {"unsupported", "oauth"}, // first=hidden OpenAI, second=visible Anthropic
	}

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}

	// With duplicate form fields, Go's FormValue returns the first value ("unsupported").
	// The handler normalizes stale subscription unsupported auth values back to OAuth.
	if updated.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q", updated.AuthMethod, models.AuthMethodOAuth)
	}
}

func TestResolveProviderAndAuth_OAuthFormValue(t *testing.T) {
	// Verify the new "oauth" form value (replacing "subscription") works for both providers
	tests := []struct {
		name           string
		provider       string
		anthropicAuth  string
		openaiAuth     string
		authMethod     string
		wantProvider   models.LLMProvider
		wantAuthMethod models.AuthMethod
	}{
		{
			name:           "anthropic oauth with api connection",
			provider:       "anthropic",
			anthropicAuth:  "oauth",
			authMethod:     "oauth",
			wantProvider:   models.ProviderAnthropic,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "anthropic oauth with unsupported auth connection normalizes to oauth",
			provider:       "anthropic",
			anthropicAuth:  "oauth",
			authMethod:     "unsupported",
			wantProvider:   models.ProviderAnthropic,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "anthropic oauth defaults to oauth when auth_method absent",
			provider:       "anthropic",
			anthropicAuth:  "oauth",
			authMethod:     "",
			wantProvider:   models.ProviderAnthropic,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "openai oauth with api connection",
			provider:       "openai",
			openaiAuth:     "oauth",
			authMethod:     "oauth",
			wantProvider:   models.ProviderOpenAI,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "openai oauth with unsupported auth connection normalizes to oauth",
			provider:       "openai",
			openaiAuth:     "oauth",
			authMethod:     "unsupported",
			wantProvider:   models.ProviderOpenAI,
			wantAuthMethod: models.AuthMethodOAuth,
		},
		{
			name:           "openai oauth defaults to oauth when auth_method absent",
			provider:       "openai",
			openaiAuth:     "oauth",
			authMethod:     "",
			wantProvider:   models.ProviderOpenAI,
			wantAuthMethod: models.AuthMethodOAuth,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotProvider, gotAuth := resolveProviderAndAuth(tt.provider, tt.anthropicAuth, tt.openaiAuth, tt.authMethod)
			if gotProvider != tt.wantProvider {
				t.Errorf("provider = %q, want %q", gotProvider, tt.wantProvider)
			}
			if gotAuth != tt.wantAuthMethod {
				t.Errorf("authMethod = %q, want %q", gotAuth, tt.wantAuthMethod)
			}
		})
	}
}

func TestCreateModel_OAuthUnsupportedAuthNormalizesOAuth(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "My OAuth unsupported auth Model")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "oauth")
	form.Set("auth_method", "unsupported")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "My OAuth unsupported auth Model" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Provider != models.ProviderAnthropic {
		t.Errorf("provider = %q, want %q", found.Provider, models.ProviderAnthropic)
	}
	if found.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q", found.AuthMethod, models.AuthMethodOAuth)
	}
}

func TestCreateModel_OAuthAPI(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "My OAuth API Model")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "oauth")
	form.Set("auth_method", "oauth")
	form.Set("model", "claude-opus-4-6")
	form.Set("max_tokens", "8192")
	form.Set("temperature", "0.5")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "My OAuth API Model" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Provider != models.ProviderAnthropic {
		t.Errorf("provider = %q, want %q", found.Provider, models.ProviderAnthropic)
	}
	if found.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q", found.AuthMethod, models.AuthMethodOAuth)
	}
}

// TestCreateModel_AnthropicOAuthEmptyAuthMethod verifies that submitting an Anthropic
// OAuth form without an auth_method field (e.g. if the JS disabled the select and the
// browser omitted it) correctly defaults to OAuth — not unsupported auth.
func TestCreateModel_AnthropicOAuthEmptyAuthMethod(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	// Do not set auth_method — simulates a disabled select being omitted by the browser.
	form := url.Values{}
	form.Set("name", "Anthropic OAuth Empty AuthMethod")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "oauth")
	form.Set("model", "claude-opus-4-6")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}
	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "Anthropic OAuth Empty AuthMethod" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q (absent auth_method should default to oauth for oauth auth type)", found.AuthMethod, models.AuthMethodOAuth)
	}
}

// TestCreateModel_OpenAIOAuthEmptyAuthMethod verifies that submitting an OpenAI
// OAuth form without an auth_method field (e.g. if the JS disabled the select and the
// browser omitted it) correctly defaults to OAuth — not unsupported auth.
func TestCreateModel_OpenAIOAuthEmptyAuthMethod(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	// Do not set auth_method — simulates a disabled select being omitted by the browser.
	form := url.Values{}
	form.Set("name", "OpenAI OAuth Empty AuthMethod")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "oauth")
	form.Set("model", "gpt-5.6-sol")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}
	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "OpenAI OAuth Empty AuthMethod" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q (absent auth_method should default to oauth for oauth auth type)", found.AuthMethod, models.AuthMethodOAuth)
	}
}

func TestCreateModel_OpenAIOAuthAPI(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "OpenAI OAuth API Model")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "oauth")
	form.Set("auth_method", "oauth")
	form.Set("model", "gpt-5.6-sol")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "OpenAI OAuth API Model" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Provider != models.ProviderOpenAI {
		t.Errorf("provider = %q, want %q", found.Provider, models.ProviderOpenAI)
	}
	if found.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q", found.AuthMethod, models.AuthMethodOAuth)
	}
}

func TestCreateModel_OpenAIOAuthUnsupportedAuthNormalizesOAuth(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "OpenAI OAuth unsupported auth Model")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "oauth")
	form.Set("auth_method", "unsupported")
	form.Set("model", "gpt-5.6-sol")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "OpenAI OAuth unsupported auth Model" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Provider != models.ProviderOpenAI {
		t.Errorf("provider = %q, want %q", found.Provider, models.ProviderOpenAI)
	}
	if found.AuthMethod != models.AuthMethodOAuth {
		t.Errorf("auth_method = %q, want %q", found.AuthMethod, models.AuthMethodOAuth)
	}
}

func TestUpdateModel_OpenAI_ChangeModelToGPT54(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create an OpenAI model with gpt-5.3-codex
	agent := &models.LLMConfig{
		Name:       "OpenAI GPT Test",
		Provider:   models.ProviderOpenAI,
		Model:      "gpt-5.3-codex",
		AuthMethod: models.AuthMethodAPIKey,
		APIKey:     "sk-openai-test",
		MaxTokens:  4096,
		IsDefault:  true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	// Edit the model, changing from gpt-5.3-codex to gpt-5.4
	form := url.Values{}
	form.Set("name", "OpenAI GPT Test")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "api_key")
	form.Set("model", "gpt-5.4")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")
	form.Set("reasoning_effort", "high")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	// Bug: normalizeOpenAICodexModel didn't include gpt-5.4, so it was silently
	// replaced with gpt-5.3-codex. The model change didn't persist.
	if updated.Model != "gpt-5.4" {
		t.Errorf("model = %q, want %q (model change did not persist)", updated.Model, "gpt-5.4")
	}
}

func TestCreateModel_OpenAI_GPT54(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "OpenAI GPT 5.4")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "api_key")
	form.Set("model", "gpt-5.4")
	form.Set("api_key", "sk-openai-test")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")
	form.Set("reasoning_effort", "high")

	req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
	}

	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "OpenAI GPT 5.4" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.Model != "gpt-5.4" {
		t.Errorf("model = %q, want %q (gpt-5.4 should be accepted)", found.Model, "gpt-5.4")
	}
}

func TestCreateModel_OpenAI_GPT6SolModelsPreserveExactModel(t *testing.T) {
	for _, model := range []string{"gpt-6.1-sol", "gpt-6-sol", "gpt-6-luna"} {
		t.Run(model, func(t *testing.T) {
			_, e, llmConfigRepo := setupTestHandler(t)
			form := url.Values{}
			form.Set("name", "OpenAI "+model)
			form.Set("provider", "openai")
			form.Set("openai_auth_type", "api_key")
			form.Set("model", model)
			form.Set("api_key", "sk-openai-test")
			form.Set("reasoning_effort", "medium")

			req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
			}

			configs, err := llmConfigRepo.List(targetOwnerContext(t))
			if err != nil {
				t.Fatalf("list error: %v", err)
			}
			var saved *models.LLMConfig
			for i := range configs {
				if configs[i].Name == "OpenAI "+model {
					saved = &configs[i]
					break
				}
			}
			if saved == nil || saved.Model != model {
				t.Fatalf("saved config = %#v, want exact model %q", saved, model)
			}
		})
	}
}

func TestCreateModel_OpenAI_UnsupportedTemperatureIsCleared(t *testing.T) {
	for _, model := range []string{"gpt-6-astra", "gpt-6.1-sol"} {
		t.Run(model, func(t *testing.T) {
			_, e, llmConfigRepo := setupTestHandler(t)
			form := url.Values{}
			form.Set("name", "OpenAI "+model)
			form.Set("provider", "openai")
			form.Set("openai_auth_type", "api_key")
			form.Set("model", model)
			form.Set("api_key", "sk-openai-test")
			form.Set("temperature", "0.8")
			form.Set("reasoning_effort", "medium")

			req := httptest.NewRequest(http.MethodPost, "/models", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("expected 303, got %d: %s", rec.Code, rec.Body.String())
			}
			configs, err := llmConfigRepo.List(targetOwnerContext(t))
			if err != nil {
				t.Fatalf("list error: %v", err)
			}
			for _, config := range configs {
				if config.Name == "OpenAI "+model {
					if config.Temperature != 0 {
						t.Fatalf("temperature = %v, want 0 for %s", config.Temperature, model)
					}
					return
				}
			}
			t.Fatalf("created %s model not found", model)
		})
	}
}

func TestNormalizeOpenAIModel(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"gpt-6-astra", "gpt-6-astra"},
		{"gpt-6.1-sol", "gpt-6.1-sol"},
		{"gpt-6-sol", "gpt-6-sol"},
		{"gpt-6-luna", "gpt-6-luna"},
		{"gpt-5.6-sol", "gpt-5.6-sol"},
		{"gpt-5.6-terra", "gpt-5.6-terra"},
		{"gpt-6.1-terra", "gpt-6.1-terra"},
		{"gpt-5.6-luna", "gpt-5.6-luna"},
		{"gpt-5.5", "gpt-5.5"},
		{"gpt-5.5-pro", "gpt-5.5-pro"},
		{"gpt-5.4", "gpt-5.4"},
		{"gpt-5.4-mini", "gpt-5.4-mini"},
		{"gpt-5.3-codex", "gpt-5.3-codex"},
		{"gpt-5.3-codex-spark", ""},
		{"gpt-5.2-codex", ""},
		{"gpt-5.1-codex-max", ""},
		{"gpt-5.1-codex", ""},
		{"gpt-5.1-codex-mini", ""},
		{"gpt-5-codex", ""},
		{"gpt-5-codex-mini", ""},
		{"", ""},                   // empty stays empty for form validation
		{"invalid-model", ""},      // unknown is rejected
		{"  gpt-5.5  ", "gpt-5.5"}, // whitespace trimmed
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := NormalizeOpenAIModelForTest(tt.input)
			if got != tt.want {
				t.Errorf("NormalizeOpenAIModelForTest(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestSupportedOpenAIModelByConnection(t *testing.T) {
	for _, auth := range []models.AuthMethod{models.AuthMethodAPIKey, models.AuthMethodOAuth} {
		for _, model := range []string{"gpt-5.2-codex", "gpt-5.1-codex", "gpt-5.1-codex-max", "gpt-5.1-codex-mini", "gpt-5-codex", "gpt-5-codex-mini", "gpt-5.3-codex-spark"} {
			if supportedOpenAIModel(model, auth) {
				t.Errorf("%s allowed with %s", model, auth)
			}
		}
		for _, model := range []string{"gpt-5.4", "gpt-5.4-mini", "gpt-5.3-codex"} {
			if supportedOpenAIModel(model, auth) != (auth == models.AuthMethodAPIKey) {
				t.Errorf("wrong retirement for %s with %s", model, auth)
			}
		}
	}
}

func TestNormalizeProviderReasoningEffort(t *testing.T) {
	tests := []struct {
		name     string
		provider models.LLMProvider
		model    string
		input    string
		want     string
	}{
		{"openai astra max", models.ProviderOpenAI, "gpt-6-astra", "max", "max"},
		{"openai astra rejects none", models.ProviderOpenAI, "gpt-6-astra", "none", ""},
		{"openai gpt-6.1 sol max", models.ProviderOpenAI, "gpt-6.1-sol", "max", "max"},
		{"openai gpt-6.1 sol rejects none", models.ProviderOpenAI, "gpt-6.1-sol", "none", ""},
		{"openai gpt-6 sol none", models.ProviderOpenAI, "gpt-6-sol", "none", "none"},
		{"openai gpt-6 luna max", models.ProviderOpenAI, "gpt-6-luna", "max", "max"},
		{"openai none", models.ProviderOpenAI, "gpt-5.6-sol", "none", "none"},
		{"openai xhigh", models.ProviderOpenAI, "gpt-5.6-sol", "xhigh", "xhigh"},
		{"openai max", models.ProviderOpenAI, "gpt-5.6-sol", "max", "max"},
		{"openai rejects max for older model", models.ProviderOpenAI, "gpt-5.4-mini", "max", ""},
		{"openai rejects ultra", models.ProviderOpenAI, "gpt-5.6-sol", "ultra", ""},
		{"anthropic max", models.ProviderAnthropic, "claude-opus-4-6", "max", "max"},
		{"anthropic rejects xhigh", models.ProviderAnthropic, "claude-opus-4-6", "xhigh", ""},
		{"anthropic opus 5.5 max", models.ProviderAnthropic, "claude-opus-5-5", "max", "max"},
		{"anthropic opus 5 low", models.ProviderAnthropic, "claude-opus-5", "low", "low"},
		{"anthropic opus 5 xhigh", models.ProviderAnthropic, "claude-opus-5", "xhigh", "xhigh"},
		{"anthropic sonnet 5 xhigh", models.ProviderAnthropic, "claude-sonnet-5", "xhigh", "xhigh"},
		{"anthropic fable 5.1 xhigh", models.ProviderAnthropic, "claude-fable-5-1", "xhigh", "xhigh"},
		{"anthropic fable 5 xhigh", models.ProviderAnthropic, "claude-fable-5", "xhigh", "xhigh"},
		{"anthropic mythos 5 xhigh", models.ProviderAnthropic, "claude-mythos-5", "xhigh", "xhigh"},
		{"anthropic opus 4.8 xhigh", models.ProviderAnthropic, "claude-opus-4-8", "xhigh", "xhigh"},
		{"anthropic opus 4.7 xhigh", models.ProviderAnthropic, "claude-opus-4-7", "xhigh", "xhigh"},
		{"anthropic rejects effort for sonnet 4.5", models.ProviderAnthropic, "claude-sonnet-4-5-20250929", "low", ""},
		{"anthropic rejects max for opus 4.5", models.ProviderAnthropic, "claude-opus-4-5-20251101", "max", ""},
		{"qwen default", models.ProviderOpenAICompatible, "qwen4-max", "", "high"},
		{"qwen low", models.ProviderOpenAICompatible, "qwen4-max", "low", "low"},
		{"qwen xhigh", models.ProviderOpenAICompatible, "qwen4-max", "xhigh", "xhigh"},
		{"qwen invalid defaults high", models.ProviderOpenAICompatible, "qwen4-max", "max", "high"},
		{"qwen preview excluded", models.ProviderOpenAICompatible, "qwen4-max-preview", "low", ""},
		{"gigachat instant", models.ProviderOpenAICompatible, "ai-sage/GigaChat4-37B-A4B", "instant", "instant"},
		{"gigachat reasoning", models.ProviderOpenAICompatible, "ai-sage/GigaChat4-708B-A41B", "reasoning", "reasoning"},
		{"gigachat rejects high", models.ProviderOpenAICompatible, "ai-sage/GigaChat4-37B-A4B", "high", ""},
		{"custom gigachat rejects mode", models.ProviderOpenAICompatible, "custom-gigachat", "instant", ""},
		{"wrong provider rejects mode", models.ProviderOpenAI, "ai-sage/GigaChat4-37B-A4B", "instant", ""},
		{"kimi k3 low", models.ProviderOpenAICompatible, "kimi-k3", "low", "low"},
		{"kimi k3 max", models.ProviderOpenAICompatible, " KIMI-K3 ", "max", "max"},
		{"kimi k3 rejects medium", models.ProviderOpenAICompatible, "kimi-k3", "medium", ""},
		{"kimi k2.7 rejects effort", models.ProviderOpenAICompatible, "kimi-k2.7-code", "high", ""},
		{"glm 5.2 minimal", models.ProviderOpenAICompatible, "glm-5.2", "minimal", "minimal"},
		{"glm 5.2 max", models.ProviderOpenAICompatible, " GLM-5.2 ", "max", "max"},
		{"glm 5.2 rejects ultra", models.ProviderOpenAICompatible, "glm-5.2", "ultra", ""},
		{"glm 5.1 rejects effort", models.ProviderOpenAICompatible, "glm-5.1", "high", ""},
		{"ollama clears effort", models.ProviderOllama, "llama", "high", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeProviderReasoningEffort(tt.provider, tt.model, tt.input); got != tt.want {
				t.Fatalf("normalizeProviderReasoningEffort(%q, %q, %q) = %q, want %q", tt.provider, tt.model, tt.input, got, tt.want)
			}
		})
	}
}

func TestCreateModel_IgnoresSubmittedMaxTokens(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "No Token Config")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "api_key")
	form.Set("model", "gpt-5.5")
	form.Set("api_key", "sk-openai-55")
	form.Set("temperature", "0")
	form.Set("reasoning_effort", "medium")
	form.Set("max_tokens", "99999")

	rec := postForm(e, "/models", form)
	assertCode(t, rec, http.StatusSeeOther)

	configs, err := llmConfigRepo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatalf("list error: %v", err)
	}

	var found *models.LLMConfig
	for i := range configs {
		if configs[i].Name == "No Token Config" {
			found = &configs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("created model not found")
	}
	if found.MaxTokens != 0 {
		t.Errorf("max_tokens = %d, want 0 because model token caps are not configurable", found.MaxTokens)
	}
}

func TestUpdateModel_IgnoresSubmittedMaxTokens(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:       "Old Token Config",
		Provider:   models.ProviderOpenAI,
		Model:      "gpt-5.5",
		APIKey:     "sk-openai",
		AuthMethod: models.AuthMethodAPIKey,
		MaxTokens:  4096,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}

	form := url.Values{}
	form.Set("name", "Updated Token Config")
	form.Set("provider", "openai")
	form.Set("openai_auth_type", "api_key")
	form.Set("model", "gpt-5.5")
	form.Set("api_key", "sk-openai")
	form.Set("temperature", "0")
	form.Set("reasoning_effort", "high")
	form.Set("max_tokens", "99999")

	rec := htmxPut(e, "/models/"+agent.ID, form)
	assertCode(t, rec, http.StatusOK)

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get updated error: %v", err)
	}
	if updated.MaxTokens != 4096 {
		t.Errorf("max_tokens = %d, want existing legacy value preserved because submitted values are ignored", updated.MaxTokens)
	}
}

func TestUpdateModel_SwitchFromSubscriptionToAPIKey(t *testing.T) {
	h, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a subscription model using OAuth.
	agent := &models.LLMConfig{
		Name:       "Sub to API",
		Provider:   models.ProviderAnthropic,
		Model:      "claude-sonnet-4-6",
		AuthMethod: models.AuthMethodOAuth,
		MaxTokens:  4096,
		IsDefault:  true,
	}
	if err := llmConfigRepo.Create(ctx, agent); err != nil {
		t.Fatalf("create error: %v", err)
	}
	_ = h

	// Update to API key
	form := url.Values{}
	form.Set("name", "Sub to API")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "api_key")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("api_key", "sk-ant-new-key")
	form.Set("max_tokens", "4096")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	updated, err := llmConfigRepo.GetByID(ctx, agent.ID)
	if err != nil {
		t.Fatalf("get error: %v", err)
	}
	if updated.Provider != models.ProviderAnthropic {
		t.Errorf("provider = %q, want %q", updated.Provider, models.ProviderAnthropic)
	}
	if updated.APIKey != "sk-ant-new-key" {
		t.Errorf("api_key not updated")
	}
}

// TestCreateModel_PreservesProjectIDInRedirect verifies that when CreateModel is called
// without an HTMX header (native form POST fallback), the redirect back to /models
// includes the project_id query param so the project picker is not reset.
func TestCreateModel_PreservesProjectIDInRedirect(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "Project Context Model")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "api_key")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("api_key", "sk-ant-proj-key")
	form.Set("temperature", "0")

	// Native POST with project_id encoded in the action URL (as the JS sets it).
	req := httptest.NewRequest(http.MethodPost, "/models?project_id=test-project-123", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// No HX-Request header — simulates native form POST fallback.
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d: %s", rec.Code, rec.Body.String())
	}
	location := rec.Header().Get("Location")
	if location != "/models?project_id=test-project-123" {
		t.Errorf("redirect Location = %q, want %q", location, "/models?project_id=test-project-123")
	}
}

// TestCreateModel_HTMX_NoNavigationPreservesProjectContext verifies that the HTMX
// submission path returns an in-place 200 response (no redirect), which means the
// browser URL (including ?project_id=) is never changed.
func TestCreateModel_HTMX_NoNavigationPreservesProjectContext(t *testing.T) {
	_, e, _ := setupTestHandler(t)

	form := url.Values{}
	form.Set("name", "HTMX Project Context Model")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "api_key")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("api_key", "sk-ant-htmx-proj-key")
	form.Set("temperature", "0")

	// HTMX POST — no redirect should happen; response is swapped in-place.
	req := httptest.NewRequest(http.MethodPost, "/models?project_id=my-project", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for HTMX request (no redirect), got %d: %s", rec.Code, rec.Body.String())
	}
	// No Location header — browser URL unchanged, project picker preserved.
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("expected no Location header on HTMX response, got %q", loc)
	}
	// Response should contain the updated models list for in-place swap.
	body := rec.Body.String()
	if !strings.Contains(body, "providers-container") {
		t.Errorf("HTMX response should contain providers-container div for in-place swap")
	}
}

// TestUpdateModel_PreservesProjectIDInRedirect verifies that the UpdateModel non-HTMX
// redirect also carries the project_id forward so editing a model doesn't reset the picker.
func TestUpdateModel_PreservesProjectIDInRedirect(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)

	// Create a model to update.
	agent := &models.LLMConfig{
		Name:      "Update Redirect Model",
		Provider:  models.ProviderAnthropic,
		Model:     "claude-sonnet-4-6",
		APIKey:    "sk-ant-update-key",
		IsDefault: false,
	}
	if err := llmConfigRepo.Create(targetOwnerContext(t), agent); err != nil {
		t.Fatalf("create: %v", err)
	}

	form := url.Values{}
	form.Set("name", "Update Redirect Model Renamed")
	form.Set("provider", "anthropic")
	form.Set("anthropic_auth_type", "api_key")
	form.Set("model", "claude-sonnet-4-6")
	form.Set("temperature", "0")

	req := httptest.NewRequest(http.MethodPost, "/models/"+agent.ID+"?project_id=proj-xyz", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// No HX-Request header — simulates native form POST fallback.
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("expected 303 redirect, got %d: %s", rec.Code, rec.Body.String())
	}
	location := rec.Header().Get("Location")
	if location != "/models?project_id=proj-xyz" {
		t.Errorf("redirect Location = %q, want %q", location, "/models?project_id=proj-xyz")
	}
}

func TestDeleteModel_RedirectToPlainModels(t *testing.T) {
	_, e, llmConfigRepo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	createAgent(t, llmConfigRepo, func(a *models.LLMConfig) { a.IsDefault = true })
	deleteCandidate := createAgent(t, llmConfigRepo, func(a *models.LLMConfig) {
		a.Name = "Delete Redirect Model"
		a.IsDefault = false
	})
	deleteReq := httptest.NewRequest(http.MethodDelete, "/models/"+deleteCandidate.ID+"?project_id=preserved-by-create-update-only", nil)
	deleteRec := httptest.NewRecorder()
	e.ServeHTTP(deleteRec, deleteReq)
	if deleteRec.Code != http.StatusSeeOther {
		t.Fatalf("delete response code = %d, want %d: %s", deleteRec.Code, http.StatusSeeOther, deleteRec.Body.String())
	}
	if location := deleteRec.Header().Get("Location"); location != "/models" {
		t.Errorf("delete redirect = %q, want /models", location)
	}

	if deleted, err := llmConfigRepo.GetByID(ctx, deleteCandidate.ID); err != nil || deleted != nil {
		t.Fatalf("deleted model = %#v, err = %v; want nil, nil", deleted, err)
	}
}

// TestCreateModel_RedirectWithoutProjectID verifies that when no project_id is in the
// URL, the redirect goes to plain /models (no dangling query param).

func TestEnrichCompatibleModelsUsesCustomDiscoveryMappings(t *testing.T) {
	payload := map[string]any{"result": map[string]any{"models": []any{
		map[string]any{"identity": map[string]any{"name": "qwen"}, "max_model_len": float64(262144), "max_output_tokens": float64(8192)},
		map[string]any{"identity": map[string]any{"name": "unknown"}},
	}}}
	got := enrichOpenAICompatibleModels(payload, llmcustomauth.Config{ModelsArrayPath: "result.models", ModelIDField: "identity.name"})
	if len(got) != 2 || got[0].ID != "qwen" || got[0].ContextLength != 262144 || got[0].MaxOutputTokens != 8192 || got[1].ID != "unknown" || got[1].ContextLength != 0 {
		t.Fatalf("mapped discovery = %+v", got)
	}
}

func TestCompatibleContextLimitsPersistThroughCreateAndEdit(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	form := url.Values{
		"name": {"Context regression"}, "provider": {"openai_compatible_vllm"}, "model": {"qwen"},
		"base_url": {"http://127.0.0.1:8000/v1/"}, "preset_slug": {"vllm"}, "transport": {"chat_completions"},
		"context_window": {"262144"}, "provider_context_window": {"262144"}, "default_max_tokens": {"4096"},
	}
	send := func(method, path string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
	}
	send(http.MethodPost, "/models")
	configs, err := repo.List(targetOwnerContext(t))
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, cfg := range configs {
		if cfg.Name == "Context regression" {
			id = cfg.ID
		}
	}
	if id == "" {
		t.Fatal("model not created")
	}
	for _, window := range []string{"262144", "65536"} {
		if window == "65536" {
			form.Set("context_window", window)
			send(http.MethodPut, "/models/"+id)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/models/"+id+"/edit-details", nil))
		var details modelEditDetails
		if rec.Code != http.StatusOK {
			t.Fatalf("edit details: %d %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &details); err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(details.ContextWindow) != window || details.ProviderContextWindow != 262144 || details.DefaultMaxTokens != 4096 {
			t.Fatalf("limits lost on edit: context=%d provider=%d output=%d", details.ContextWindow, details.ProviderContextWindow, details.DefaultMaxTokens)
		}
	}
}

func TestUpdateModelStep5RequestBodyPersistence(t *testing.T) {
	const savedBody = `{"provider_option":true,"nested":{"value":42}}`
	for _, tc := range []struct {
		name, preset, model string
		fields              url.Values
		want                string
		status              int
	}{
		{name: "omitted preserves saved body", preset: "stepfun", model: "step-5", want: savedBody},
		{name: "submitted body replaces saved body", preset: "stepfun", model: "step-5", fields: url.Values{"extra_body_json": {`{"replacement":true}`}}, want: `{"replacement":true}`},
		{name: "empty body explicitly clears", preset: "stepfun", model: "step-5", fields: url.Values{"extra_body_json": {""}}},
		{name: "clear flag clears omitted body", preset: "stepfun", model: "step-5", fields: url.Values{"clear_extra_body": {"on"}}},
		{name: "invalid body rejected without losing saved body", preset: "stepfun", model: "step-5", fields: url.Values{"extra_body_json": {`{"broken":`}}, want: savedBody, status: http.StatusBadRequest},
		{name: "preview still clears", preset: "stepfun", model: "step-5-preview"},
		{name: "other model still clears", preset: "stepfun", model: "step-3.7-flash"},
		{name: "case variant still clears", preset: "stepfun", model: "STEP-5"},
		{name: "step plan still clears", preset: "stepfun_step_plan", model: "step-5"},
		{name: "other preset still clears", preset: "openrouter", model: "step-5"},
		{name: "other preset submitted body still clears", preset: "openrouter", model: "step-5", fields: url.Values{"extra_body_json": {savedBody}}},
		{name: "custom still preserves", preset: "custom", model: "step-5", want: savedBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, e, repo := setupTestHandler(t)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			agent := &models.LLMConfig{Name: "Saved Step 5", Provider: models.ProviderOpenAICompatible,
				AuthMethod: models.AuthMethodAPIKey, APIKey: "test-key", Model: "step-5", PresetSlug: "stepfun",
				BaseURL: "https://api.stepfun.ai/v1/", Transport: "chat_completions", ExtraBodyJSON: savedBody}
			require.NoError(t, repo.Create(ctx, agent))
			form := url.Values{
				"name": {agent.Name}, "provider": {"openai_compatible"}, "model": {tc.model},
				"base_url": {agent.BaseURL}, "preset_slug": {tc.preset}, "transport": {agent.Transport},
				"reasoning_effort": {"xhigh"}, "context_window": {"128000"}, "default_max_tokens": {"8000"},
				"extra_headers_json": {`{"X-Custom":"value"}`}, "auth_header_name": {"X-Custom-Key"},
			}
			for key, values := range tc.fields {
				form[key] = values
			}
			req := httptest.NewRequest(http.MethodPut, "/models/"+agent.ID, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			status := tc.status
			if status == 0 {
				status = http.StatusSeeOther
			}
			require.Equal(t, status, rec.Code, rec.Body.String())
			updated, err := repo.GetByID(ctx, agent.ID)
			require.NoError(t, err)
			require.Equal(t, tc.want, updated.ExtraBodyJSON)
			if status == http.StatusSeeOther {
				require.Equal(t, tc.model, updated.Model)
				require.Equal(t, 128000, updated.ContextWindow)
				require.Equal(t, 8000, updated.DefaultMaxTokens)
				if tc.preset != "custom" {
					require.Empty(t, updated.ExtraHeadersJSON)
					require.Empty(t, updated.AuthHeaderName)
				}
			}
		})
	}
}

func TestDisconnectModelOAuthConnectionJSON(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	cfg := &models.LLMConfig{Name: "Account", Provider: models.ProviderOpenAI, Model: "gpt-one", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "access", OAuthRefreshToken: "refresh"}
	require.NoError(t, repo.Create(targetOwnerContext(t), cfg))
	req := httptest.NewRequest(http.MethodPost, "/models/"+cfg.ID+"/oauth/disconnect", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"saved":true}`, rec.Body.String())
	require.Empty(t, rec.Header().Get("Location"))
	loaded, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), cfg.ID)
	require.NoError(t, err)
	require.True(t, loaded.OAuthNeedsReauth)
	require.Equal(t, cfg.OAuthConnectionID, loaded.OAuthConnectionID)
	require.Empty(t, loaded.OAuthAccessToken)
}

func TestCustomOAuthConfigChangesIgnoreRetiredFields(t *testing.T) {
	saved := `{"enabled":true,"retired_field":true,"refresh_url":"http://192.168.1.5/token"}`
	if customOAuthConfigChanged(saved, `{"enabled":true,"refresh_url":"http://192.168.1.5/token"}`) {
		t.Fatal("dropping a retired field would disconnect OAuth")
	}
	if !customOAuthConfigChanged(saved, `{"enabled":true,"refresh_url":"http://192.168.1.6/token"}`) {
		t.Fatal("changing the token endpoint must require reauthorization")
	}
}
