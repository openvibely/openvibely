package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestProviderAPIKeyPreviewAndSave(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic", "gemini"} {
		t.Run(provider, func(t *testing.T) {
			h, e, repo := setupTestHandler(t)
			calls := 0
			h.providerCatalogFetch = func(_ context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
				calls++
				require.Equal(t, models.AuthMethodAPIKey, cfg.AuthMethod)
				require.Equal(t, models.LLMProvider(provider), cfg.Provider)
				require.Empty(t, cfg.BaseURL)
				if cfg.APIKey != "fixture-key" {
					return nil, errors.New("rejected " + cfg.APIKey)
				}
				return []models.DiscoveredModel{{ID: "first", Name: "First model", Visible: true}, {ID: "hidden"}, {ID: "second", Visible: true}}, nil
			}
			form := url.Values{"provider": {provider}, "auth_method": {"api_key"}, "base_url": {"https://ignored.example.org"}}
			assertCode(t, postForm(e, "/providers/preview", form), 400)
			require.Zero(t, calls)
			form.Set("api_key", "invalid-credential")
			rec := postForm(e, "/providers/preview", form)
			assertCode(t, rec, 502)
			require.NotContains(t, rec.Body.String(), "invalid-credential")
			form.Set("api_key", " fixture-key ")
			rec = postForm(e, "/providers/preview", form)
			assertCode(t, rec, 200)
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			require.NotContains(t, rec.Body.String(), "fixture-key")
			var result struct {
				ID     string                  `json:"preview_id"`
				Models []providerSettingsModel `json:"models"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
			require.NotEmpty(t, result.ID)
			require.Len(t, result.Models, 2)
			require.Equal(t, "First model", result.Models[0].Label)
			form.Set("preview_id", result.ID)
			form.Set("name", "Work")
			form.Set("default_id", "second")
			form.Set("model_settings", `[{"id":"first","context_window":64000}]`)
			form.Set("api_key", "other-key")
			rec = postForm(e, "/providers", form)
			assertCode(t, rec, 409)
			require.Contains(t, rec.Body.String(), "preview_expired")
			form.Set("api_key", "fixture-key")
			req := httptest.NewRequest(http.MethodPost, "/providers", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec = httptest.NewRecorder()
			e.ServeHTTP(rec, req.WithContext(models.WithPrincipal(req.Context(), models.Principal{UserID: "other-user"})))
			assertCode(t, rec, 409)
			form.Set("default_id", "hidden")
			assertCode(t, postForm(e, "/providers", form), 400)
			cards, err := repo.ListProviderConnections(t.Context())
			require.NoError(t, err)
			require.Empty(t, cards)
			form.Set("default_id", "second")
			assertCode(t, postForm(e, "/providers", form), 303)
			require.Equal(t, 2, calls, "saving should reuse the successful preview")
			cards, err = repo.ListProviderConnections(t.Context())
			require.NoError(t, err)
			require.Len(t, cards, 1)
			require.Equal(t, "live", cards[0].CatalogSource)
			configs, err := repo.List(t.Context())
			require.NoError(t, err)
			saved := map[string]models.LLMConfig{}
			for _, cfg := range configs {
				if cfg.ProviderConnectionID == cards[0].ID {
					saved[cfg.Model] = cfg
				}
			}
			require.Equal(t, 64000, saved["first"].ContextWindow)
			require.True(t, saved["second"].IsDefault)
			form.Set("name", "Additional")
			assertCode(t, postForm(e, "/providers", form), 409)
		})
	}
}

func TestProviderExpiredPreviewKeepsDraft(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	catalog := []models.DiscoveredModel{{ID: "first", Visible: true}, {ID: "second", Visible: true}}
	calls := 0
	h.providerCatalogFetch = func(_ context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
		calls++
		require.Equal(t, "fixture-key", cfg.APIKey)
		return catalog, nil
	}
	form := url.Values{"provider": {"openai"}, "auth_method": {"api_key"}, "api_key": {"fixture-key"}}
	rec := postForm(e, "/providers/preview", form)
	assertCode(t, rec, 200)
	var preview struct {
		ID string `json:"preview_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &preview))
	h.expireKeyPreviewCatalog(preview.ID)
	form.Set("preview_id", preview.ID)
	form.Set("default_id", "second")
	form.Set("model_settings", `[{"id":"first","context_window":64000}]`)

	form.Set("api_key", "different-key")
	assertCode(t, postForm(e, "/providers", form), 409)
	require.Equal(t, 1, calls, "changed credentials must not trigger a refresh")
	form.Set("api_key", "fixture-key")
	catalog = nil
	assertCode(t, postForm(e, "/providers", form), 502)
	for _, missing := range []string{"first", "second"} {
		catalog = []models.DiscoveredModel{{ID: "first", Visible: missing != "first"}, {ID: "second", Visible: missing != "second"}}
		rec = postForm(e, "/providers", form)
		assertCode(t, rec, 400)
		require.Contains(t, rec.Body.String(), "preview_model_unavailable")
		require.Contains(t, rec.Body.String(), missing)
	}
	cards, err := repo.ListProviderConnections(t.Context())
	require.NoError(t, err)
	require.Empty(t, cards)

	// A new model and a different order must not move the edits to another model.
	catalog = []models.DiscoveredModel{{ID: "third", Visible: true}, {ID: "second", Visible: true}, {ID: "first", Visible: true}}
	assertCode(t, postForm(e, "/providers", form), 303)
	require.Equal(t, 5, calls)
	configs, err := repo.List(t.Context())
	require.NoError(t, err)
	saved := map[string]models.LLMConfig{}
	for _, cfg := range configs {
		saved[cfg.Model] = cfg
	}
	require.Contains(t, saved, "third")
	require.True(t, saved["second"].IsDefault)
	require.Equal(t, 64000, saved["first"].ContextWindow)
	h.expireKeyPreviewCatalog(preview.ID) // A late timer cannot restore a consumed preview.
	form.Set("name", "Additional")
	assertCode(t, postForm(e, "/providers", form), 409)
}

func TestProviderAPIKeyPreviewCustomEndpoint(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/models" || r.Header.Get("Authorization") != "Bearer fixture-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"data":[{"id":"test-model","name":"Endpoint model"}]}`)
	}))
	defer upstream.Close()
	h, e, _ := setupTestHandler(t)
	form := url.Values{"provider": {"local"}, "auth_method": {"api_key"}, "api_key": {"fixture-key"}, "base_url": {upstream.URL + "/v1/"}}
	rec := postForm(e, "/providers/preview", form)
	assertCode(t, rec, 200)
	require.Contains(t, rec.Body.String(), "Endpoint model")
	var result struct {
		ID string `json:"preview_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	form.Set("preview_id", result.ID)
	form.Set("model_settings", "[]")
	h.expireKeyPreviewCatalog(result.ID)
	form.Set("base_url", upstream.URL+"/other")
	assertCode(t, postForm(e, "/providers", form), 409)
	form.Set("base_url", upstream.URL+"/v1")
	assertCode(t, postForm(e, "/providers", form), 303)
}

func TestProviderWorkspacePreviewAndSave(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
	t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://workspace.example.org")
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "workspace-secret")
	h, e, repo := setupTestHandler(t)
	calls := 0
	h.providerCatalogFetch = func(_ context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
		calls++
		require.Equal(t, "workspace-secret", cfg.APIKey)
		require.Equal(t, "https://workspace.example.org/inference/v1/models", cfg.ModelsURL)
		return []models.DiscoveredModel{{ID: "workspace-model", Visible: true}}, nil
	}
	form := url.Values{"provider": {"openvibely"}, "auth_method": {"api_key"}, "api_key": {"ignored"}, "base_url": {"https://ignored.example.org"}}
	rec := postForm(e, "/providers/preview", form)
	assertCode(t, rec, 200)
	require.NotContains(t, rec.Body.String(), "workspace-secret")
	var preview struct {
		ID     string                  `json:"preview_id"`
		Models []providerSettingsModel `json:"models"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &preview))
	require.NotEmpty(t, preview.ID)
	require.Len(t, preview.Models, 1)
	require.Equal(t, "workspace-model", preview.Models[0].ID)
	form.Set("preview_id", preview.ID)
	form.Set("auth_method", "oauth") // Hidden form selection, resolved by the server.
	form.Set("default_id", "workspace-model")
	form.Set("model_settings", `[{"id":"workspace-model","context_window":64000}]`)
	h.expireKeyPreviewCatalog(preview.ID)
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "replacement")
	assertCode(t, postForm(e, "/providers", form), 409)
	cards, err := repo.ListProviderConnections(t.Context())
	require.NoError(t, err)
	require.Empty(t, cards)
	t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "workspace-secret")
	assertCode(t, postForm(e, "/providers", form), 303)
	require.Equal(t, 2, calls)
	configs, err := repo.List(t.Context())
	require.NoError(t, err)
	found := false
	for _, cfg := range configs {
		if cfg.PresetSlug != "openvibely" {
			continue
		}
		stored, err := repo.GetByID(t.Context(), cfg.ID)
		require.NoError(t, err)
		require.Empty(t, stored.APIKey)
		if stored.Model == "workspace-model" {
			found = true
			require.True(t, stored.IsDefault)
			require.Equal(t, 64000, stored.ContextWindow)
		}
	}
	require.True(t, found)
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	form.Set("auth_method", "api_key")
	assertCode(t, postForm(e, "/providers/preview", form), 400)
	require.Equal(t, 2, calls)
}
