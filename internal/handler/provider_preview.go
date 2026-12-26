package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/labstack/echo/v4"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service/providerdiscovery"
)

const previewConnectionID = "preview"

func selectablePreviewModel(m models.DiscoveredModel) bool {
	return m.Visible && m.ID != "" && m.ID != "pending-discovery"
}

// PreviewProviderModels discovers models with the temporary sign-in. Only the
// settings view leaves the server. The catalog expires with the setup session.
func (h *Handler) PreviewProviderModels(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	key := c.Request().Header.Get(modelOAuthSetupHeader)
	ctx, cancel := context.WithTimeout(c.Request().Context(), 45*time.Second)
	defer cancel()
	cfg, err := h.modelOAuthSetupConfig(key, true, ctx)
	if err != nil {
		return err
	}
	switch cfg.Provider {
	case models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderGemini:
	case models.ProviderOpenAICompatible:
		if cfg.PresetSlug != "openvibely" {
			return echo.NewHTTPError(400, "Unsupported provider")
		}
	default:
		return echo.NewHTTPError(400, "Unsupported provider")
	}
	modelOAuthSetups.Lock()
	session := modelOAuthSetups.sessions[key]
	if session == nil || session.targetID != "" {
		modelOAuthSetups.Unlock()
		return echo.NewHTTPError(409, "Connect a new account to preview models.")
	}
	catalog := session.preview
	modelOAuthSetups.Unlock()
	if catalog == nil {
		fetch := h.providerCatalogFetch
		if fetch == nil {
			fetch = (providerdiscovery.Client{HTTP: llmcustomauth.NewHTTPClient(25*time.Second, false)}).Fetch
		}
		catalog, err = fetch(ctx, *cfg)
		if err != nil || !slices.ContainsFunc(catalog, selectablePreviewModel) {
			return echo.NewHTTPError(http.StatusBadGateway, "Couldn’t load models. Try again or save to discover them later.")
		}
		modelOAuthSetups.Lock()
		if modelOAuthSetups.sessions[key] != session || session.config.OAuthAccessToken != cfg.OAuthAccessToken {
			modelOAuthSetups.Unlock()
			return echo.NewHTTPError(409, "Sign-in changed. Connect again.")
		}
		if session.preview == nil {
			session.preview = catalog
		}
		catalog = session.preview
		modelOAuthSetups.Unlock()
	}
	workers, err := h.workerRepo.GetMaxWorkers(ctx)
	if err != nil {
		return err
	}
	configs := make([]models.LLMConfig, 0, len(catalog))
	for _, m := range catalog {
		if selectablePreviewModel(m) {
			configs = append(configs, previewConfig(cfg, m))
		}
	}
	items := providerSettingsModels(configs, previewConnectionID, workers)
	return c.JSON(http.StatusOK, map[string]any{"models": items})
}

// Use the same capability and default resolution as the saved model editor.
// Provider IDs stand in for local row IDs until the creation transaction.
func previewConfig(provider *models.LLMConfig, m models.DiscoveredModel) models.LLMConfig {
	metadata, _ := json.Marshal(m)
	return models.LLMConfig{
		Provider: provider.Provider, AuthMethod: provider.AuthMethod, PresetSlug: provider.PresetSlug,
		ID: m.ID, Model: m.ID, ProviderConnectionID: previewConnectionID,
		DiscoveryVisible: true, DiscoveredModelJSON: string(metadata),
		ProviderContextWindow: m.ContextWindow, ProviderMaxOutputTokens: m.MaxOutputTokens,
		ReasoningEffort: m.DefaultEffort,
	}
}

// Called only after attachModelOAuthSetup has verified the actor and connection.
func (h *Handler) stageProviderModels(c echo.Context, cfg *models.LLMConfig, key string) error {
	modelOAuthSetups.Lock()
	var catalog []models.DiscoveredModel
	if session := modelOAuthSetups.sessions[key]; session != nil && session.config.OAuthAccessToken == cfg.OAuthAccessToken {
		catalog = session.preview
	}
	modelOAuthSetups.Unlock()
	if catalog == nil {
		return echo.NewHTTPError(409, "Load models again before saving.")
	}
	edits, err := h.providerModelEdits(c)
	if err != nil {
		return err
	}
	available := make(map[string]models.DiscoveredModel)
	var seed models.DiscoveredModel
	for _, m := range catalog {
		if !selectablePreviewModel(m) {
			continue
		}
		if seed.ID == "" || m.ID == cfg.Model {
			seed = m
		}
		available[m.ID] = m
	}
	defaultID := c.FormValue("default_id")
	if _, ok := available[defaultID]; defaultID != "" && !ok {
		return echo.NewHTTPError(400, "Unknown default model")
	}
	for _, edit := range edits {
		model, ok := available[edit.ID]
		if !ok {
			return echo.NewHTTPError(400, "Unknown provider model")
		}
		if err := validateProviderModelEdit(previewConfig(cfg, model), edit); err != nil {
			return err
		}
	}
	// Keep the credential owner selectable even when the account lacks the
	// built-in seed model. Managed providers keep their dedicated owner row.
	if cfg.Model != "pending-discovery" {
		cfg.Model, cfg.ReasoningEffort = seed.ID, seed.DefaultEffort
	}
	cfg.PendingProviderCatalog = &models.PendingProviderCatalog{Catalog: catalog, Edits: edits, DefaultID: defaultID}
	return nil
}
