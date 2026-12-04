package handler

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestProviderConnectionsDiscoverModelsWithoutManualConfiguration(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	h.providerCatalogFetch = func(ctx context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
		return []models.DiscoveredModel{{ID: "future-chat-model", Name: "Future", Visible: true, ContextWindow: 500000}, {ID: "internal-only", Visible: false}}, nil
	}
	for _, name := range []string{"Personal", "Work"} {
		rec := postForm(e, "/providers", url.Values{"name": {name}, "provider": {"openai"}, "auth_method": {"api_key"}, "api_key": {"secret-" + name}})
		require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
		require.Equal(t, "/providers", rec.Header().Get("Location"))
	}
	require.Eventually(t, func() bool {
		ps, err := repo.ListProviderConnections(t.Context())
		if err != nil || len(ps) != 2 {
			return false
		}
		for _, p := range ps {
			if p.CatalogSource != "live" {
				return false
			}
		}
		return true
	}, 3*time.Second, 10*time.Millisecond)
	ps, err := repo.ListProviderConnections(t.Context())
	require.NoError(t, err)
	require.Len(t, ps, 2)
	options, err := repo.ListPickerOptions(t.Context())
	require.NoError(t, err)
	seen := map[string]string{}
	for _, cfg := range options {
		if cfg.ProviderConnectionID != "" {
			require.Equal(t, "future-chat-model", cfg.Model)
			full, err := repo.GetByID(t.Context(), cfg.ID)
			require.NoError(t, err)
			require.Equal(t, "secret-"+cfg.ProviderConnectionName, full.APIKey)
			seen[cfg.ProviderConnectionID] = cfg.ID
		}
	}
	require.Len(t, seen, 2)
	page := htmxGet(e, "/providers")
	require.Equal(t, http.StatusOK, page.Code)
	require.Contains(t, page.Body.String(), "Personal")
	require.Contains(t, page.Body.String(), "Work")
	require.NotContains(t, page.Body.String(), "secret-Personal")
	require.NotContains(t, page.Body.String(), "OpenRouter")
	require.NotContains(t, page.Body.String(), "name=\"model\" required")
}

func TestProviderPickerRetainsRetiredSelectionWithoutOfferingIt(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	cfg := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "private-key", Model: "retired-model"}
	require.NoError(t, repo.Create(t.Context(), cfg))
	p, err := repo.AttachProviderConnection(t.Context(), cfg.ID, "Personal")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(t.Context(), p.ID, []models.DiscoveredModel{{ID: "replacement", Visible: true}}, "live"))
	rec := htmxGet(e, "/conversation/model-options?server_id=local&current_id="+cfg.ID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `data-value="`+cfg.ID+`"`)
	require.Contains(t, rec.Body.String(), `data-picker-hidden="true"`)
	require.NotContains(t, rec.Body.String(), "private-key")
	rec = htmxGet(e, "/conversation/model-options?server_id=local")
	require.NotContains(t, rec.Body.String(), `data-value="`+cfg.ID+`"`)
}
