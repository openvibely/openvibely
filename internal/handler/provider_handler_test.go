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
	"sync/atomic"
	"testing"
	"time"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/llm/ollama"
	compatible "github.com/openvibely/openvibely/internal/llm/openai_compatible"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func TestProviderConnectionsDiscoverModelsWithoutManualConfiguration(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	h.providerCatalogFetch = func(ctx context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
		return []models.DiscoveredModel{{ID: "future-chat-model", Name: "Future", Visible: true, ContextWindow: 500000}, {ID: "internal-only", Visible: false}}, nil
	}
	for _, name := range []string{"Personal", "Work"} {
		rec := postForm(e, "/providers", url.Values{"name": {name}, "provider": {"openai"}, "auth_method": {"api_key"}, "api_key": {"secret-" + name}})
		require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
		require.Equal(t, "/providers", rec.Header().Get("Location"))
	}

	ps, err := repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Len(t, ps, 2)
	for _, p := range ps {
		require.Equal(t, "live", p.CatalogSource, "Save must finish discovery before redirecting")
	}
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	seen := map[string]string{}
	for _, cfg := range options {
		if cfg.ProviderConnectionID != "" {
			require.Equal(t, "future-chat-model", cfg.Model)
			full, err := repo.GetByID(ctx, cfg.ID)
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
	require.NotContains(t, page.Body.String(), `hx-trigger="every`)
	require.NotContains(t, page.Body.String(), `hx-get="/providers"`)
	require.NotContains(t, page.Body.String(), "name=\"model\" required")
}

func TestProviderPickerRetainsRetiredSelectionWithoutOfferingIt(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	cfg := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "private-key", Model: "retired-model"}
	p, err := repo.CreateProviderConnection(targetOwnerContext(t), cfg, "Personal")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(targetOwnerContext(t), p.ID, []models.DiscoveredModel{{ID: "replacement", Visible: true}}, "live"))
	rec := htmxGet(e, "/conversation/model-options?server_id=local&current_id="+cfg.ID)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `data-value="`+cfg.ID+`"`)
	require.Contains(t, rec.Body.String(), `data-picker-hidden="true"`)
	require.NotContains(t, rec.Body.String(), "private-key")
	rec = htmxGet(e, "/conversation/model-options?server_id=local")
	require.NotContains(t, rec.Body.String(), `data-value="`+cfg.ID+`"`)
}

func TestProviderReconnectDuringDiscoveryQueuesFreshCatalog(t *testing.T) {
	h, _, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	cfg := &models.LLMConfig{Name: "Race", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, Model: "saved"}
	p, err := repo.CreateProviderConnection(ctx, cfg, "Race")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "saved", Visible: true}}, "live"))
	entered := make(chan int, 2)
	releaseOld := make(chan struct{})
	releaseNew := make(chan struct{})
	calls := 0
	h.providerCatalogFetch = func(ctx context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
		calls++
		call := calls
		entered <- call
		release := releaseOld
		id := "stale"
		if call > 1 {
			release = releaseNew
			id = "fresh"
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
		}
		return []models.DiscoveredModel{{ID: id, Visible: true}}, nil
	}
	h.refreshProviderLater(ctx, *p, true)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("discovery did not start")
	}
	current, err := repo.GetByID(ctx, cfg.ID)
	require.NoError(t, err)
	// Saving the connection invalidates the in-flight snapshot even if the account ID is unchanged.
	require.NoError(t, repo.Update(ctx, current))
	actionDone := make(chan struct{})
	go func() {
		h.refreshProviderForAction(ctx, *p)
		close(actionDone)
	}()
	require.Eventually(t, func() bool {
		h.providerRefreshMu.Lock()
		defer h.providerRefreshMu.Unlock()
		return h.providerRefreshPending[p.ID]
	}, 3*time.Second, time.Millisecond)
	close(releaseOld)
	select {
	case n := <-entered:
		require.Equal(t, 2, n)
	case <-time.After(3 * time.Second):
		t.Fatal("reconnect refresh was lost")
	}
	cached, err := repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, "saved", cached.Catalog[0].ID)
	select {
	case <-actionDone:
		t.Fatal("action returned before the reconnected catalog was saved")
	default:
	}
	close(releaseNew)
	select {
	case <-actionDone:
	case <-time.After(3 * time.Second):
		t.Fatal("action did not finish after discovery")
	}
	require.Eventually(t, func() bool {
		cached, err := repo.GetProviderConnection(ctx, p.ID)
		return err == nil && cached.Catalog[0].ID == "fresh"
	}, 3*time.Second, 10*time.Millisecond)
}

func TestLegacyModelSettingsOpensProvidersWithoutHostedPresets(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	for _, path := range []string{"/models", "/providers"} {
		page := htmxGet(e, path)
		require.Equal(t, http.StatusOK, page.Code)
		require.Contains(t, page.Body.String(), "Add provider")
		require.NotContains(t, page.Body.String(), "OpenRouter")
		require.NotContains(t, page.Body.String(), "model-modal")
	}
}

func TestProviderDisappearanceRetainsRuntimeDefaultsAndChatPreferences(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	cfg := &models.LLMConfig{Name: "Saved work account", Provider: models.ProviderOpenAI, Model: "gpt-5.6-luna", AuthMethod: models.AuthMethodAPIKey, APIKey: "work-key"}
	p, err := repo.CreateProviderConnection(ctx, cfg, "Work")
	require.NoError(t, err)
	peer := &models.LLMConfig{Name: "Personal peer", Provider: models.ProviderOpenAI, Model: cfg.Model, AuthMethod: models.AuthMethodAPIKey, APIKey: "personal-key"}
	_, err = repo.CreateProviderConnection(ctx, peer, "Personal")
	require.NoError(t, err)
	project, err := h.projectRepo.GetByID(ctx, "default")
	require.NoError(t, err)
	require.NotNil(t, project)
	project.DefaultAgentConfigID = &cfg.ID
	require.NoError(t, h.projectRepo.Update(ctx, project))
	require.NoError(t, h.settingsRepo.Set(ctx, "conversation.chat.model.default", `{"agent_id":"`+cfg.ID+`","overrides":{}}`))
	require.NoError(t, h.settingsRepo.Set(ctx, modelFavoritesSettingKey, `{"`+cfg.ID+`":true}`))
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "replacement", Visible: true}}, "live"))
	for _, selection := range []string{"default", cfg.ID} {
		resolved, err := h.selectTaskAgent(ctx, "default", selection, "test", false)
		require.NoError(t, err)
		require.NotNil(t, resolved)
		require.Equal(t, cfg.ID, resolved.ID)
		require.Equal(t, "work-key", resolved.APIKey)
	}
	options := htmxGet(e, "/conversation/model-options?server_id=local&project_id=default")
	require.Equal(t, http.StatusOK, options.Code)
	require.Contains(t, options.Body.String(), `data-picker-effective-id="`+cfg.ID+`"`)
	preferences := htmxGet(e, "/conversation/model-settings?project_id=default")
	require.Equal(t, http.StatusOK, preferences.Code, preferences.Body.String())
	require.Contains(t, preferences.Body.String(), `"agent_id":"`+cfg.ID+`"`)
	favorites := htmxGet(e, "/ui/model-favorites")
	require.Equal(t, http.StatusOK, favorites.Code)
	require.JSONEq(t, `{"`+cfg.ID+`":true}`, favorites.Body.String())
	require.NotContains(t, favorites.Body.String(), peer.ID)
}

func TestLocalProviderOptionsCreateDiscoverableConnections(t *testing.T) {
	for kind, endpoint := range map[string]string{"sglang": "http://localhost:30000/v1", "litellm": "http://localhost:4000/v1", "local": "http://localhost:8000/v1"} {
		t.Run(kind, func(t *testing.T) {
			h, e, repo := setupTestHandler(t)
			seen := make(chan models.LLMConfig, 1)
			h.providerCatalogFetch = func(ctx context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
				seen <- cfg
				return []models.DiscoveredModel{{ID: "served-model", Visible: true}}, nil
			}
			rec := postForm(e, "/providers", url.Values{"name": {kind}, "provider": {kind}, "auth_method": {"api_key"}})
			require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
			select {
			case cfg := <-seen:
				require.Equal(t, endpoint, cfg.BaseURL)
				require.Equal(t, kind, cfg.PresetSlug)
				require.Equal(t, "chat_completions", cfg.Transport)
			case <-time.After(3 * time.Second):
				t.Fatal("discovery did not run")
			}
			require.Eventually(t, func() bool {
				ps, err := repo.ListProviderConnections(targetOwnerContext(t))
				return err == nil && len(ps) == 1 && ps[0].CatalogSource == "live"
			}, 3*time.Second, 10*time.Millisecond)
		})
	}
}

func TestProviderDefaultPreservesCredentialOwner(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	owner := &models.LLMConfig{Name: "Custom OAuth", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodOAuth, Model: "original", BaseURL: "https://example.com/v1", OAuthAccessToken: "access", OAuthRefreshToken: "refresh"}
	conn, err := repo.CreateProviderConnection(ctx, owner, owner.Name)
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, conn.ID, []models.DiscoveredModel{{ID: "child", Visible: true}}, "live"))
	before, err := repo.GetByID(ctx, owner.ID)
	require.NoError(t, err)
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	var childID string
	for _, option := range options {
		if option.ProviderConnectionID == conn.ID && option.Model == "child" {
			childID = option.ID
		}
	}
	require.NotEmpty(t, childID)
	rec := postForm(e, "/providers/"+conn.ID+"/settings", url.Values{"name": {owner.Name}, "default_id": {childID}})
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	current, err := repo.GetDefault(ctx)
	require.NoError(t, err)
	require.Equal(t, "child", current.Model)
	require.Equal(t, conn.ID, current.ProviderConnectionID)
	require.Equal(t, "access", current.OAuthAccessToken)
	after, err := repo.GetByID(ctx, owner.ID)
	require.NoError(t, err)
	require.Equal(t, before.DiscoveryFingerprint(), after.DiscoveryFingerprint())
	require.Equal(t, before.OAuthConfigRevision, after.OAuthConfigRevision)
}

func TestProviderExplicitRefreshReturnsSavedResultWithoutPolling(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	cfg := &models.LLMConfig{Name: "Work", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, Model: "saved", APIKey: "test-key"}
	p, err := repo.CreateProviderConnection(targetOwnerContext(t), cfg, "Work")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(targetOwnerContext(t), p.ID, []models.DiscoveredModel{{ID: "saved", Visible: true}}, "live"))
	for _, fail := range []bool{false, true} {
		h.providerCatalogFetch = func(ctx context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
			if fail {
				return nil, errors.New("discovery unavailable")
			}
			return []models.DiscoveredModel{{ID: "new-model", Visible: true}}, nil
		}
		response := postForm(e, "/providers/"+p.ID+"/refresh", url.Values{})
		require.Equal(t, http.StatusSeeOther, response.Code)
		cached, err := repo.GetProviderConnection(targetOwnerContext(t), p.ID)
		require.NoError(t, err)
		require.Equal(t, "new-model", cached.Catalog[0].ID, "response must reflect completed discovery; failure keeps cache")
	}
}

func TestProviderModalSaveExplicitConfirmation(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	h.providerCatalogFetch = func(context.Context, models.LLMConfig) ([]models.DiscoveredModel, error) {
		return []models.DiscoveredModel{{ID: "test-model", Visible: true}}, nil
	}
	values := url.Values{"name": {"Work"}, "provider": {"openai"}, "auth_method": {"api_key"}, "api_key": {"test-key"}}
	req := httptest.NewRequest(http.MethodPost, "/providers", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"saved":true}`, rec.Body.String())
	require.Empty(t, rec.Header().Get("Location"))
	connections, err := repo.ListProviderConnections(targetOwnerContext(t))
	require.NoError(t, err)
	require.Len(t, connections, 1)
	require.Equal(t, "live", connections[0].CatalogSource)
}

func TestProviderUnifiedSettingsSave(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	h.providerCatalogFetch = func(context.Context, models.LLMConfig) ([]models.DiscoveredModel, error) {
		return []models.DiscoveredModel{{ID: "local-model", Name: " \t\u00a0", Visible: true, ContextWindow: 128000, MaxOutputTokens: 8192}}, nil
	}
	rec := postForm(e, "/providers", url.Values{"name": {"Local"}, "provider": {"vllm"}, "auth_method": {"api_key"}, "base_url": {"http://localhost:8000/v1"}, "api_key": {"saved-key"}})
	require.Equal(t, 303, rec.Code, rec.Body.String())
	ps, err := repo.ListProviderConnections(targetOwnerContext(t))
	require.NoError(t, err)
	require.Len(t, ps, 1)
	require.NoError(t, h.workerRepo.SetMaxWorkers(testOrgContext(t), 7))
	details := htmxGet(e, "/providers/"+ps[0].ID+"/settings")
	require.Equal(t, 200, details.Code)
	require.Equal(t, "no-store", details.Header().Get("Cache-Control"))
	require.Contains(t, details.Body.String(), "saved-key")
	modal := htmxGet(e, "/providers/"+ps[0].ID+"/reconnect")
	require.Equal(t, http.StatusOK, modal.Code)
	require.Equal(t, "no-store", modal.Header().Get("Cache-Control"))
	require.Contains(t, modal.Body.String(), "data-provider-modal-host")
	require.Contains(t, modal.Body.String(), "provider-edit-"+ps[0].ID)
	require.NotContains(t, modal.Body.String(), "saved-key")
	require.NotContains(t, modal.Body.String(), `id="main-content"`)
	require.Equal(t, http.StatusNotFound, htmxGet(e, "/providers/missing/reconnect").Code)
	require.Contains(t, details.Body.String(), `"supports_temperature":true`)
	var payload struct {
		Models []providerSettingsModel `json:"models"`
	}
	require.NoError(t, json.Unmarshal(details.Body.Bytes(), &payload))
	require.NotEmpty(t, payload.Models)
	entry := payload.Models[0]
	require.Equal(t, "local-model", entry.Label)
	require.Zero(t, entry.ContextWindow, "default must remain inherited in storage")
	require.EqualValues(t, 128000, entry.Effective["context_window"])
	require.EqualValues(t, 8192, entry.Effective["default_max_tokens"])
	require.EqualValues(t, 7, entry.Effective["max_workers"])
	require.EqualValues(t, 1800, entry.Effective["worker_timeout"])
	require.Equal(t, entry.Defaults["context_window"], entry.Effective["context_window"])

	options, err := repo.ListPickerOptions(targetOwnerContext(t))
	require.NoError(t, err)
	var id string
	for _, m := range options {
		if m.ProviderConnectionID == ps[0].ID {
			id = m.ID
		}
	}
	require.NotEmpty(t, id)
	rec = postForm(e, "/providers/"+ps[0].ID+"/settings", url.Values{"name": {"Should not save"}, "model_settings": {`[{"id":"` + id + `","context_window":32000,"max_workers":10}]`}})
	require.Equal(t, 400, rec.Code)
	require.JSONEq(t, `{"code":"model_worker_limit","message":"Max workers cannot exceed the global worker limit of 7."}`, rec.Body.String())
	rec = postForm(e, "/providers/"+ps[0].ID+"/settings", url.Values{"name": {"Should not save"}, "model_settings": {`[{"id":"` + id + `","worker_timeout":9223372037}]`}})
	require.Equal(t, http.StatusBadRequest, rec.Code)
	unchanged, err := repo.GetByID(targetOwnerContext(t), id)
	require.NoError(t, err)
	require.Zero(t, unchanged.WorkerTimeout)
	require.Zero(t, unchanged.MaxWorkers)
	require.Zero(t, unchanged.ContextWindow)
	changed, _ := h.providerCatalogWatch()
	rec = postForm(e, "/providers/"+ps[0].ID+"/settings", url.Values{"name": {"Local renamed"}, "model_settings": {`[{"id":"` + id + `","context_window":32000,"default_max_tokens":4096,"temperature":0.6,"max_workers":3}]`}, "default_id": {id}})
	require.Equal(t, 303, rec.Code, rec.Body.String())
	select {
	case <-changed:
	default:
		t.Fatal("provider settings save did not notify catalog subscribers")
	}
	cfg, err := repo.GetByID(targetOwnerContext(t), id)
	require.NoError(t, err)
	require.Equal(t, 32000, cfg.ContextWindow)
	require.Equal(t, 4096, cfg.DefaultMaxTokens)
	require.Equal(t, "saved-key", cfg.APIKey)
	require.True(t, cfg.IsDefault)
}

func TestProviderSettingsOutputControlVisibility(t *testing.T) {
	for _, tc := range []struct {
		provider string
		want     bool
	}{
		{"openai", false}, {"anthropic", false}, {"gemini", false}, {"vllm", true}, {"ollama", true},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			h, e, repo := setupTestHandler(t)
			h.providerCatalogFetch = func(context.Context, models.LLMConfig) ([]models.DiscoveredModel, error) {
				return []models.DiscoveredModel{{ID: "test-model", Visible: true, MaxOutputTokens: 128000}}, nil
			}
			rec := postForm(e, "/providers", url.Values{"name": {"Test"}, "provider": {tc.provider}, "auth_method": {"api_key"}, "api_key": {"test-key"}, "base_url": {"http://localhost:8000/v1"}})
			require.Equal(t, 303, rec.Code, rec.Body.String())
			ps, err := repo.ListProviderConnections(targetOwnerContext(t))
			require.NoError(t, err)
			require.Len(t, ps, 1)
			details := htmxGet(e, "/providers/"+ps[0].ID+"/settings")
			require.Equal(t, 200, details.Code)
			var payload struct {
				Models []providerSettingsModel `json:"models"`
			}
			require.NoError(t, json.Unmarshal(details.Body.Bytes(), &payload))
			require.NotEmpty(t, payload.Models)
			require.Equal(t, tc.want, payload.Models[0].SupportsOutputLimit)
		})
	}
}

func TestProviderOptionalFirstConnectionName(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	h.providerCatalogFetch = func(context.Context, models.LLMConfig) ([]models.DiscoveredModel, error) {
		return []models.DiscoveredModel{{ID: "test-model", Visible: true}}, nil
	}
	create := func(kind, name string, status int) {
		t.Helper()
		rec := postForm(e, "/providers", url.Values{"name": {name}, "provider": {kind}, "auth_method": {"api_key"}, "api_key": {"test-key"}})
		require.Equal(t, status, rec.Code, rec.Body.String())
	}
	create("anthropic", "  ", http.StatusSeeOther)
	create("anthropic", "", http.StatusBadRequest)
	create("anthropic", " ANTHROPIC ", http.StatusBadRequest)
	create("anthropic", "Work", http.StatusSeeOther)
	create("anthropic", "work", http.StatusBadRequest)
	create("vllm", "", http.StatusSeeOther)
	create("lmstudio", "", http.StatusSeeOther)
	create("vllm", "", http.StatusBadRequest)
	connections, err := repo.ListProviderConnections(targetOwnerContext(t))
	require.NoError(t, err)
	names := []string{}
	for _, p := range connections {
		names = append(names, p.Name)
	}
	require.ElementsMatch(t, []string{"Anthropic", "Work", "vLLM", "LM Studio"}, names)
}

func TestProviderSettingsExcludeRemovedModelsAfterRefresh(t *testing.T) {
	_, e, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	cfg := &models.LLMConfig{Name: "OpenVibely", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodAPIKey, Model: "beam-contributor"}
	p, err := repo.CreateProviderConnection(ctx, cfg, "OpenVibely")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "beam-contributor", Visible: true}}, "live"))
	before := htmxGet(e, "/providers/"+p.ID+"/settings")
	require.Equal(t, http.StatusOK, before.Code)
	require.Contains(t, before.Body.String(), "beam-contributor")

	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "muse-ember-1.1", Visible: true}, {ID: "hidden-model", Visible: false}}, "live"))
	after := htmxGet(e, "/providers/"+p.ID+"/settings")
	require.Equal(t, http.StatusOK, after.Code)
	var payload struct {
		Models []providerSettingsModel `json:"models"`
	}
	require.NoError(t, json.Unmarshal(after.Body.Bytes(), &payload))
	require.Len(t, payload.Models, 1)
	require.Equal(t, "muse-ember-1.1", payload.Models[0].Label)
	saved, err := repo.GetByID(ctx, cfg.ID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Equal(t, "beam-contributor", saved.Model)
	require.False(t, saved.DiscoveryVisible)
}

func TestProviderCatalogStartupRefreshesFreshConnections(t *testing.T) {
	h, _, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic} {
		cfg := &models.LLMConfig{Name: string(provider), Provider: provider, AuthMethod: models.AuthMethodAPIKey, APIKey: "test", Model: "cached"}
		p, err := repo.CreateProviderConnection(ctx, cfg, string(provider))
		require.NoError(t, err)
		require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "cached", Visible: true}}, "live"))
	}
	h.providerCatalogFetch = func(ctx context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
		if cfg.Provider == models.ProviderAnthropic {
			return nil, errors.New("offline")
		}
		return []models.DiscoveredModel{{ID: "new", Visible: true}}, nil
	}
	h.RefreshProviderCatalogs(ctx, false)
	require.Empty(t, h.providerRefreshDone)
	h.RefreshProviderCatalogs(ctx, true)
	require.Len(t, h.providerRefreshDone, 2)
	for id, done := range h.providerRefreshDone {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("startup discovery timed out")
		}
		p, err := repo.GetProviderConnection(ctx, id)
		require.NoError(t, err)
		require.Len(t, p.Catalog, 1)
		if p.Provider == models.ProviderAnthropic {
			require.Equal(t, "cached", p.Catalog[0].ID)
		} else {
			require.Equal(t, "new", p.Catalog[0].ID)
		}
	}
}

func TestProviderCatalogBackgroundRefreshByOrganization(t *testing.T) {
	for _, name := range []string{"startup", "scheduled", "scoped"} {
		t.Run(name, func(t *testing.T) {
			h, _, repo, env := setupTestHandlerWithStores(t)
			require.NoError(t, env.Fixtures.SeedOrganizationOwner(t.Context(), "second", models.BootstrapUserID))
			first := targetOwnerContext(t)
			second := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
			api, err := repo.CreateProviderConnection(first, &models.LLMConfig{Name: "API", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "test", Model: "cached"}, "API")
			require.NoError(t, err)
			oauth, err := repo.CreateProviderConnection(second, &models.LLMConfig{Name: "OAuth", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, Model: "cached"}, "OAuth")
			require.NoError(t, err)
			owners := map[string]context.Context{api.ID: first, oauth.ID: second}
			if name == "startup" {
				for id, owner := range owners {
					require.NoError(t, repo.SaveProviderCatalog(owner, id, []models.DiscoveredModel{{ID: "cached", Visible: true}}, "live"))
				}
			}
			h.providerCatalogFetch = func(ctx context.Context, _ models.LLMConfig) ([]models.DiscoveredModel, error) {
				org, _ := persistence.MaintenanceOrg(ctx)
				return []models.DiscoveredModel{{ID: "model-" + org, Visible: true}}, nil
			}
			run := t.Context()
			if name == "scoped" {
				run = persistence.WithMaintenanceOrg(run, "second")
				delete(owners, api.ID)
			}
			h.RefreshProviderCatalogs(run, name == "startup")
			require.Len(t, h.providerRefreshDone, len(owners))
			for id, owner := range owners {
				select {
				case <-h.providerRefreshDone[id]:
				case <-time.After(3 * time.Second):
					t.Fatal("catalog refresh timed out")
				}
				p, err := repo.GetProviderConnection(owner, id)
				require.NoError(t, err)
				require.NotNil(t, p)
				require.Len(t, p.Catalog, 1)
				actor, _ := models.PrincipalFromContext(owner)
				require.Equal(t, "model-"+actor.OrgID, p.Catalog[0].ID)
			}
		})
	}
}

func TestProviderCatalogExpiresAfterOneHour(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	fresh := time.Now().Add(-59 * time.Minute)
	stale := time.Now().Add(-time.Hour)
	p := models.ProviderConnection{ID: "expired", FetchedAt: &fresh}
	require.Nil(t, h.refreshProviderLater(t.Context(), p, false))
	p.FetchedAt = &stale
	done := h.refreshProviderLater(t.Context(), p, false)
	require.NotNil(t, done)
	<-done
}

func TestProviderCatalogRecordsTimeoutAfterDiscoveryDeadline(t *testing.T) {
	h, _, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	cfg := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "test", Model: "cached"}
	p, err := repo.CreateProviderConnection(ctx, cfg, "Personal")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "cached", Visible: true}}, "live"))
	p, err = repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	h.providerCatalogFetch = func(work context.Context, _ models.LLMConfig) ([]models.DiscoveredModel, error) {
		<-work.Done()
		return nil, work.Err()
	}
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	select {
	case <-h.refreshProviderLater(short, *p, true):
	case <-time.After(3 * time.Second):
		t.Fatal("discovery did not finish")
	}
	updated, err := repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, context.DeadlineExceeded.Error(), updated.LastError)
	require.Equal(t, p.Catalog, updated.Catalog)
}

func TestProviderCatalogCancellationPreservesStatus(t *testing.T) {
	h, _, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	cfg := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "test", Model: "cached"}
	p, err := repo.CreateProviderConnection(ctx, cfg, "Personal")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "cached", Visible: true}}, "live"))
	p, err = repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	server, shutdown := context.WithCancel(ctx)
	defer shutdown()
	h.providerCatalogFetch = func(work context.Context, _ models.LLMConfig) ([]models.DiscoveredModel, error) {
		shutdown()
		return nil, work.Err()
	}
	select {
	case <-h.refreshProviderLater(server, *p, true):
	case <-time.After(3 * time.Second):
		t.Fatal("canceled discovery did not finish")
	}
	require.ErrorIs(t, server.Err(), context.Canceled)
	updated, err := repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	require.Empty(t, updated.LastError)
	require.Equal(t, p.Catalog, updated.Catalog)
}

func TestLocalHTTPProviderSetupToInference(t *testing.T) {
	for _, kind := range []string{"ollama", "lmstudio", "vllm", "local"} {
		t.Run(kind, func(t *testing.T) {
			var catalogs atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/tags":
					catalogs.Add(1)
					io.WriteString(w, `{"models":[{"name":"local-model","model":"local-model"}]}`)
				case "/api/ps":
					io.WriteString(w, `{"models":[]}`)
				case "/v1/models":
					catalogs.Add(1)
					io.WriteString(w, `{"data":[{"id":"local-model"}]}`)
				case "/v1/chat/completions":
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			_, e, repo := setupTestHandler(t)
			ctx := targetOwnerContext(t)
			endpoint := server.URL + "/v1"
			form := url.Values{"name": {kind}, "provider": {kind}, "auth_method": {"api_key"}, "base_url": {endpoint}}
			rec := postForm(e, "/providers", form)
			require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
			providers, err := repo.ListProviderConnections(ctx)
			require.NoError(t, err)
			require.Len(t, providers, 1)
			require.Equal(t, "live", providers[0].CatalogSource)
			path := "/providers/" + providers[0].ID
			form.Set("endpoint_changed", "true")
			form.Set("base_url", "ftp://localhost/v1")
			require.Equal(t, http.StatusBadRequest, postForm(e, path+"/settings", form).Code)
			form.Set("base_url", strings.Replace(endpoint, "127.0.0.1", "localhost", 1))
			rec = postForm(e, path+"/settings", form)
			require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
			before := catalogs.Load()
			require.Equal(t, http.StatusSeeOther, postForm(e, path+"/refresh", url.Values{}).Code)
			require.Greater(t, catalogs.Load(), before)
			options, err := repo.ListPickerOptions(ctx)
			require.NoError(t, err)
			var id string
			for _, option := range options {
				if option.ProviderConnectionID == providers[0].ID && option.Model == "local-model" {
					id = option.ID
				}
			}
			require.NotEmpty(t, id)
			cfg, err := repo.GetByID(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, cfg)
			req := llmcontracts.AgentRequest{Agent: *cfg, Message: "Say hi", Operation: llmcontracts.OperationDirect}
			var result llmcontracts.AgentResult
			if kind == "ollama" {
				require.Equal(t, form.Get("base_url"), cfg.OllamaBaseURL)
				result, err = ollama.New(nil, nil).Call(ctx, req, t.TempDir(), nil)
			} else {
				require.Equal(t, form.Get("base_url"), cfg.BaseURL)
				result, err = compatible.New(nil, nil).Call(ctx, req, t.TempDir())
			}
			require.NoError(t, err)
			require.Equal(t, "Hello", result.Output)
		})
	}
}
