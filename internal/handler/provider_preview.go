package handler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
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
		catalog, err = h.fetchPreviewCatalog(ctx, *cfg)
		if err != nil {
			return err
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
	return h.renderProviderPreview(c, cfg, catalog, "")
}

func (h *Handler) fetchPreviewCatalog(ctx context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
	catalog, err := h.fetchProviderCatalog(ctx, cfg)
	if err != nil || !slices.ContainsFunc(catalog, selectablePreviewModel) {
		return nil, echo.NewHTTPError(http.StatusBadGateway, "Couldn’t load models. Check the connection and try again.")
	}
	return catalog, nil
}

// Keep only the catalog and its binding, never the API key. Each open form
// gets its own snapshot so a later preview cannot replace an earlier draft.
type providerKeyPreview struct {
	actorID, fingerprint string
	catalog              []models.DiscoveredModel
	expires              time.Time
}

// Release the catalog after 15 minutes. The bounded map keeps the small
// binding so Save can refresh a draft only for the original connection.
func (h *Handler) expireKeyPreviewCatalog(id string) {
	h.providerRefreshMu.Lock()
	defer h.providerRefreshMu.Unlock()
	if preview, ok := h.providerKeyPreviews[id]; ok {
		preview.catalog = nil
		h.providerKeyPreviews[id] = preview
	}
}

func (h *Handler) forgetKeyPreview(id string) {
	h.providerRefreshMu.Lock()
	defer h.providerRefreshMu.Unlock()
	delete(h.providerKeyPreviews, id)
}

func (h *Handler) PreviewAPIKeyModels(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 16384)
	if err := c.Request().ParseForm(); err != nil {
		return echo.NewHTTPError(400, "Invalid connection")
	}
	cfg, err := newProviderConfig(c)
	if err != nil {
		return err
	}
	if cfg.AuthMethod != models.AuthMethodAPIKey {
		return echo.NewHTTPError(400, "Connect your account before loading models.")
	}
	ctx, cancel := context.WithTimeout(c.Request().Context(), 45*time.Second)
	defer cancel()
	discovery := providerDiscoveryConfig(*cfg)
	catalog, err := h.fetchPreviewCatalog(ctx, discovery)
	if err != nil {
		return err
	}
	actor, _ := models.PrincipalFromContext(h.projectRuntimePrincipalContext(ctx))
	id := rand.Text()
	const lifetime = 15 * time.Minute
	preview := providerKeyPreview{actorID: actor.UserID, fingerprint: discovery.DiscoveryFingerprint(), catalog: catalog, expires: time.Now().Add(lifetime)}
	h.providerRefreshMu.Lock()
	if h.providerKeyPreviews == nil {
		h.providerKeyPreviews = make(map[string]providerKeyPreview)
	}
	if len(h.providerKeyPreviews) >= 16 {
		var oldest string
		for k, p := range h.providerKeyPreviews {
			if oldest == "" || p.expires.Before(h.providerKeyPreviews[oldest].expires) {
				oldest = k
			}
		}
		delete(h.providerKeyPreviews, oldest)
	}
	h.providerKeyPreviews[id] = preview
	h.providerRefreshMu.Unlock()
	time.AfterFunc(lifetime, func() { h.expireKeyPreviewCatalog(id) })
	return h.renderProviderPreview(c, cfg, catalog, id)
}

func (h *Handler) renderProviderPreview(c echo.Context, cfg *models.LLMConfig, catalog []models.DiscoveredModel, id string) error {
	workers, err := h.workerRepo.GetMaxWorkers(c.Request().Context())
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
	response := map[string]any{"models": items}
	if id != "" {
		response["preview_id"] = id
	}
	return c.JSON(http.StatusOK, response)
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

// Only stage settings for models discovered with these exact credentials.
func (h *Handler) stageProviderModels(c echo.Context, cfg *models.LLMConfig, key string) error {
	var catalog []models.DiscoveredModel
	if cfg.AuthMethod == models.AuthMethodAPIKey {
		actor, _ := models.PrincipalFromContext(h.projectRuntimePrincipalContext(c.Request().Context()))
		id := c.FormValue("preview_id")
		h.providerRefreshMu.Lock()
		preview, ok := h.providerKeyPreviews[id]
		h.providerRefreshMu.Unlock()
		discovery := providerDiscoveryConfig(*cfg)
		if !ok || preview.actorID != actor.UserID || preview.fingerprint != discovery.DiscoveryFingerprint() {
			return echo.NewHTTPError(409, map[string]string{"code": "preview_expired", "message": "Couldn’t verify the original connection. Review your edits before reloading models."})
		}
		catalog = preview.catalog
		if catalog == nil || !time.Now().Before(preview.expires) {
			ctx, cancel := context.WithTimeout(c.Request().Context(), 45*time.Second)
			defer cancel()
			fresh, err := h.fetchPreviewCatalog(ctx, discovery)
			if err != nil {
				return err
			}
			catalog = fresh
		}
	} else {
		modelOAuthSetups.Lock()
		if session := modelOAuthSetups.sessions[key]; session != nil && session.config.OAuthAccessToken == cfg.OAuthAccessToken {
			catalog = session.preview
		}
		modelOAuthSetups.Unlock()
		if catalog == nil {
			return echo.NewHTTPError(409, "Load models again before saving.")
		}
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
	unavailable := func(id string) error {
		return echo.NewHTTPError(400, map[string]string{"code": "preview_model_unavailable", "message": "Model “" + id + "” is no longer available. Your changes haven’t been saved."})
	}
	defaultID := c.FormValue("default_id")
	if _, ok := available[defaultID]; defaultID != "" && !ok {
		return unavailable(defaultID)
	}
	for _, edit := range edits {
		model, ok := available[edit.ID]
		if !ok {
			return unavailable(edit.ID)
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
