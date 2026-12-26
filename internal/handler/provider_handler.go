package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/internal/persistence"
	"net/http"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service/providerdiscovery"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func (h *Handler) ListProviders(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	connections, err := h.llmConfigRepo.ListProviderConnections(c.Request().Context())
	if err != nil {
		return err
	}
	for _, p := range connections {
		h.refreshProviderLater(context.WithoutCancel(c.Request().Context()), p, false)
	}
	_, workspaceToken := managedinference.WorkspaceCredential()
	projectID, _ := h.getCurrentProjectID(c)
	return h.renderCardBrowserPage(c, projectID, h.parseCardPageRequest(c), false,
		pages.ProvidersContent(connections, workspaceToken != "", h.desktopMode), func(projects []models.Project, id string) templ.Component {
			return pages.ProvidersPage(projects, id, connections, workspaceToken != "", h.desktopMode)
		})
}

// ProviderReconnectModal returns an editor fragment for the account rail.
func (h *Handler) ProviderReconnectModal(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	p, err := h.llmConfigRepo.GetProviderConnection(c.Request().Context(), c.Param("id"))
	if err != nil {
		return err
	}
	if p == nil {
		return echo.NewHTTPError(http.StatusNotFound)
	}
	projectID, _ := h.getCurrentProjectID(c)
	return render(c, http.StatusOK, pages.ProviderReconnectContent(*p, projectID, h.desktopMode))
}

// All local windows watch the same channel. Rotating it wakes every reader
// without holding a per-window subscription or blocking the discovery worker.
func (h *Handler) providerCatalogWatch() (<-chan struct{}, string) {
	h.providerRefreshMu.Lock()
	defer h.providerRefreshMu.Unlock()
	if h.providerCatalogChanged == nil {
		h.providerCatalogChanged = make(chan struct{})
	}
	return h.providerCatalogChanged, h.providerCatalogRevision
}

func (h *Handler) notifyProviderCatalogChange(before, after []models.DiscoveredModel) {
	// Compare the persisted representation (omitempty fields can round-trip as nil).
	old, _ := json.Marshal(before)
	next, _ := json.Marshal(after)
	if bytes.Equal(old, next) {
		return
	}
	h.broadcastProviderCatalog()
}

func (h *Handler) broadcastProviderCatalog() {
	h.providerRefreshMu.Lock()
	defer h.providerRefreshMu.Unlock()
	h.providerCatalogRevision = time.Now().UTC().Format(time.RFC3339Nano)
	if h.providerCatalogChanged != nil {
		close(h.providerCatalogChanged)
	}
	h.providerCatalogChanged = make(chan struct{})
}

// Discovery never blocks a picker and retries at most once per five minutes.
// Each Handler owns its work, so independent stores cannot share credentials.
func (h *Handler) refreshProviderLater(ctx context.Context, p models.ProviderConnection, force bool) <-chan struct{} {
	if remote.RoutingServer(ctx) != "" {
		return nil
	}
	if !force && p.FetchedAt != nil && time.Since(*p.FetchedAt) < time.Hour {
		return nil
	}
	h.providerRefreshMu.Lock()
	if h.providerRefresh == nil {
		h.providerRefresh = make(map[string]time.Time)
	}
	last, ok := h.providerRefresh[p.ID]
	if ok && (last.IsZero() || (!force && time.Since(last) < 5*time.Minute)) {
		if force && last.IsZero() {
			if h.providerRefreshPending == nil {
				h.providerRefreshPending = map[string]bool{}
			}
			h.providerRefreshPending[p.ID] = true
		}
		done := h.providerRefreshDone[p.ID]
		h.providerRefreshMu.Unlock()
		return done
	}
	if h.providerRefreshDone == nil {
		h.providerRefreshDone = make(map[string]chan struct{})
	}
	done := make(chan struct{})
	h.providerRefreshDone[p.ID] = done
	h.providerRefresh[p.ID] = time.Time{}
	h.providerRefreshMu.Unlock()
	go func() {
		defer close(done)
		defer func() {
			h.providerRefreshMu.Lock()
			again := h.providerRefreshPending[p.ID]
			delete(h.providerRefreshPending, p.ID)
			h.providerRefresh[p.ID] = time.Now()
			h.providerRefreshMu.Unlock()
			if again && ctx.Err() == nil {
				if latest, err := h.llmConfigRepo.GetProviderConnection(ctx, p.ID); err == nil && latest != nil {
					h.refreshProviderLater(ctx, *latest, true)
				}
			}
		}()
		work, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		// Discovery may have exhausted its entire deadline before reporting failure.
		recordFailure := func(message, fingerprint string) error {
			// Server shutdown cancels discovery without a provider failure.
			if errors.Is(work.Err(), context.Canceled) {
				return nil
			}
			saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(work), 5*time.Second)
			defer cancelSave()
			return h.llmConfigRepo.SetProviderDiscoveryErrorIfCurrent(saveCtx, p.ID, message, fingerprint)
		}
		cfg, err := h.llmConfigRepo.GetByID(work, p.ConfigID)
		if err != nil || cfg == nil {
			return
		}
		if cfg.IsManagedGuest() {
			fresh, err := managedinference.EnsureGuest(work, h.llmConfigRepo, *cfg, llmcustomauth.NewHTTPClient(10*time.Second, false))
			if err != nil {
				_ = recordFailure(err.Error(), cfg.DiscoveryFingerprint())
				return
			}
			cfg = &fresh
		}
		fingerprint := cfg.DiscoveryFingerprint()
		previous := p.Catalog
		if len(previous) == 0 && !cfg.IsManagedGuest() {
			fallback := providerdiscovery.Bundled(*cfg)
			if len(fallback) > 0 {
				if err := h.llmConfigRepo.SaveProviderCatalogIfCurrent(work, p.ID, fallback, "bundled", fingerprint); err == nil {
					h.notifyProviderCatalogChange(previous, fallback)
					previous = fallback
				}
			}
		}
		catalog, err := h.fetchProviderCatalog(work, providerDiscoveryConfig(*cfg))
		if err != nil {
			if errors.Is(recordFailure(err.Error(), fingerprint), persistence.ErrProviderDiscoveryStale) {
				h.refreshProviderLater(ctx, p, true)
			}
			return
		}
		if err = h.llmConfigRepo.SaveProviderCatalogIfCurrent(work, p.ID, catalog, "live", fingerprint); err != nil {
			if errors.Is(err, persistence.ErrProviderDiscoveryStale) {
				h.refreshProviderLater(ctx, p, true)
				return
			}
			_ = recordFailure("Could not save refreshed models.", fingerprint)
			return
		}
		h.notifyProviderCatalogChange(previous, catalog)

	}()
	return done
}

// Resolve workspace credentials on a copy for discovery and preview validation.
// The config passed to persistence must never contain the workspace token.
func providerDiscoveryConfig(cfg models.LLMConfig) models.LLMConfig {
	if cfg.Provider == models.ProviderOpenAICompatible && cfg.PresetSlug == "openvibely" && cfg.AuthMethod == models.AuthMethodAPIKey {
		_, cfg.APIKey = managedinference.WorkspaceCredential()
	}
	return cfg
}

func (h *Handler) fetchProviderCatalog(ctx context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
	private := cfg.Provider == models.ProviderOllama || openAICompatiblePresetUsesPrivateEndpoints(cfg.PresetSlug)
	auth, parseErr := llmcustomauth.ParseConfig(cfg.CustomAuthConfigJSON)
	if parseErr == nil {
		private = private || auth.AllowPrivateEndpoints
	}
	fetch := h.providerCatalogFetch
	if fetch == nil {
		client := llmcustomauth.NewHTTPClient(25*time.Second, private)
		if cfg.IsManagedGuest() {
			client = managedinference.GuestHTTPClient(client, h.llmConfigRepo, cfg)
		}
		fetch = (providerdiscovery.Client{HTTP: client}).Fetch
	}
	return fetch(ctx, cfg)
}

// Explicit actions return updated cards after discovery; page loads and scheduled
// refreshes continue to use the cached catalog without waiting.
func (h *Handler) refreshProviderForAction(ctx context.Context, p models.ProviderConnection) {
	done := h.refreshProviderLater(context.WithoutCancel(ctx), p, true)
	for done != nil {
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
		// A reconnect during discovery can queue another fetch. Wait for it too.
		h.providerRefreshMu.Lock()
		done = nil
		if last, ok := h.providerRefresh[p.ID]; ok && last.IsZero() {
			done = h.providerRefreshDone[p.ID]
		}
		h.providerRefreshMu.Unlock()
	}
}

// Modal saves require explicit confirmation; regular forms retain redirect behavior.
func providerActionSaved(c echo.Context) error {
	if strings.Contains(c.Request().Header.Get("Accept"), "application/json") {
		return c.JSON(http.StatusOK, map[string]bool{"saved": true})
	}
	return c.Redirect(http.StatusSeeOther, "/providers")
}

func (h *Handler) RefreshProvider(c echo.Context) error {
	p, err := h.llmConfigRepo.GetProviderConnection(c.Request().Context(), c.Param("id"))
	if err != nil {
		return err
	}
	if p == nil {
		return echo.NewHTTPError(404, "Provider connection not found")
	}
	h.refreshProviderForAction(c.Request().Context(), *p)
	return providerActionSaved(c)
}

func (h *Handler) RenameProvider(c echo.Context) error {
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 8192)
	if err := h.llmConfigRepo.RenameProviderConnection(c.Request().Context(), c.Param("id"), c.FormValue("name")); err != nil {
		return echo.NewHTTPError(400, err.Error())
	}
	h.broadcastProviderCatalog()
	return providerActionSaved(c)
}

func (h *Handler) CreateProvider(c echo.Context) error {
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 1<<20)
	if err := c.Request().ParseForm(); err != nil {
		return echo.NewHTTPError(400, "Invalid connection")
	}
	name := strings.TrimSpace(c.FormValue("name"))
	if len(name) > 160 {
		return echo.NewHTTPError(400, "Enter an account name of 1–160 characters")
	}
	auth := models.AuthMethod(c.FormValue("auth_method"))
	if auth != models.AuthMethodAPIKey && auth != models.AuthMethodOAuth {
		return nil, echo.NewHTTPError(400, "Choose API key or OAuth")
	}
	cfg := &models.LLMConfig{AuthMethod: auth, APIKey: strings.TrimSpace(c.FormValue("api_key"))}
	kind := c.FormValue("provider")
	switch kind {
	case "openai", "anthropic", "gemini":
		cfg.Provider = models.LLMProvider(kind)
		for _, m := range models.ProviderModels(cfg.Provider) {
			if models.BuiltInModelSupportedForAuth(cfg.Provider, m.ID, auth) {
				cfg.Model = m.ID
				break
			}
		}
		if auth == models.AuthMethodAPIKey && cfg.APIKey == "" {
			return nil, echo.NewHTTPError(400, "API key is required")
		}
	case "openvibely":
		cfg.Provider = models.ProviderOpenAICompatible
		configureManagedInference(cfg)
		cfg.Model = "pending-discovery"
	case "ollama", "lmstudio", "vllm", "sglang", "litellm", "local":
		if auth != models.AuthMethodAPIKey {
			return nil, echo.NewHTTPError(400, "Local connections use an optional API key")
		}
		endpoint := strings.TrimRight(strings.TrimSpace(c.FormValue("base_url")), "/")
		if endpoint == "" {
			switch kind {
			case "ollama":
				endpoint = "http://localhost:11434"
			case "lmstudio":
				endpoint = "http://localhost:1234/v1"
			case "sglang":
				endpoint = "http://localhost:30000/v1"
			case "litellm":
				endpoint = "http://localhost:4000/v1"
			default:
				endpoint = "http://localhost:8000/v1"
			}
		}
		if _, err := llmcustomauth.ValidateEndpoint(endpoint, true); err != nil {
			return nil, echo.NewHTTPError(400, err.Error())
		}
		cfg.Model = "pending-discovery"
		cfg.Provider = models.ProviderOpenAICompatible
		cfg.BaseURL = endpoint
		cfg.PresetSlug = kind
		cfg.Transport = "chat_completions"
		cfg.CustomAuthConfigJSON = llmcustomauth.MarshalConfig(llmcustomauth.Config{AllowPrivateEndpoints: true})
		if kind == "ollama" {
			cfg.Provider = models.ProviderOllama
			cfg.OllamaBaseURL = endpoint
		}
	default:
		return nil, echo.NewHTTPError(400, "Unsupported provider")
	}
	return cfg, nil
}

func (h *Handler) CreateProvider(c echo.Context) error {
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 1<<20)
	if err := c.Request().ParseForm(); err != nil {
		return echo.NewHTTPError(400, "Invalid connection")
	}
	name := strings.TrimSpace(c.FormValue("name"))
	if len(name) > 160 {
		return echo.NewHTTPError(400, "Enter an account name of 1–160 characters")
	}
	cfg, err := newProviderConfig(c)
	if err != nil {
		return err
	}
	connections, err := h.llmConfigRepo.ListProviderConnections(c.Request().Context())
	if err != nil {
		return err
	}
	for _, existing := range connections {
		if existing.Provider != cfg.Provider || (cfg.Provider == models.ProviderOpenAICompatible && existing.PresetSlug != cfg.PresetSlug) {
			continue
		}
		if name == "" {
			return echo.NewHTTPError(400, "Enter a name for this additional connection")
		}
		if strings.EqualFold(strings.TrimSpace(existing.Name), name) {
			return echo.NewHTTPError(400, "Choose a distinct connection name")
		}
	}
	if name == "" {
		name = map[string]string{
			"openvibely": "OpenVibely", "openai": "OpenAI", "anthropic": "Anthropic", "gemini": "Google Gemini",
			"ollama": "Ollama", "lmstudio": "LM Studio", "vllm": "vLLM", "sglang": "SGLang", "litellm": "LiteLLM", "local": "Custom endpoint",
		}[c.FormValue("provider")]
	}
	var setupKey string
	if cfg.AuthMethod == models.AuthMethodOAuth {
		cfg.APIKey = ""
		cfg.OAuthConnectionID = strings.TrimSpace(c.FormValue("oauth_connection_id"))
		var err error
		setupKey, err = h.attachModelOAuthSetup(c, cfg)
		if err != nil {
			return err
		}
		if setupKey == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "Connect your account before saving.")
		}
	}
	if c.FormValue("model_settings") != "" || c.FormValue("default_id") != "" {
		if err := h.stageProviderModels(c, cfg, setupKey); err != nil {
			return err
		}
	}
	// The connection name is independent of the internal, globally unique row name.
	cfg.Name = fmt.Sprintf("%s · %d", name, time.Now().UnixNano())
	p, err := h.llmConfigRepo.CreateProviderConnection(c.Request().Context(), cfg, name)
	if err != nil {
		if errors.Is(err, persistence.ErrProviderNameConflict) || errors.Is(err, persistence.ErrInvalidProviderModelSettings) {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		return providerAccountSaveError(err, 0)
	}
	if setupKey != "" {
		removeModelOAuthSetup(setupKey)
	}
	if cfg.PendingProviderCatalog != nil {
		h.broadcastProviderCatalog()
	} else {
		h.refreshProviderForAction(c.Request().Context(), *p)
	}
	h.syncAccountUsage()
	return providerActionSaved(c)
}

// SaveProviderOAuth applies a completed temporary sign-in to the existing account.
func (h *Handler) SaveProviderOAuth(c echo.Context) error {
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 16384)
	p, err := h.llmConfigRepo.GetProviderConnection(c.Request().Context(), c.Param("id"))
	if err != nil {
		return err
	}
	if p == nil {
		return echo.NewHTTPError(http.StatusNotFound, "Provider not found")
	}
	cfg, err := h.llmConfigRepo.GetByID(c.Request().Context(), p.ConfigID)
	if err != nil {
		return err
	}
	if cfg == nil || cfg.AuthMethod != models.AuthMethodOAuth {
		return echo.NewHTTPError(http.StatusBadRequest, "Choose an OAuth connection")
	}
	fingerprint := cfg.DiscoveryFingerprint()
	if cfg.IsManagedGuest() {
		configureManagedInference(cfg)
		cfg.OAuthConnectionID = c.FormValue("oauth_connection_id")
	}
	// Reconnect this identity, never substitute another saved account.
	if c.FormValue("oauth_connection_id") != cfg.OAuthConnectionID {
		return echo.NewHTTPError(http.StatusConflict, "Account selection changed")
	}
	key, err := h.attachModelOAuthSetup(c, cfg)
	if err != nil {
		return err
	}
	if key == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "Complete sign-in before saving")
	}
	if err = h.llmConfigRepo.SaveProviderSettings(c.Request().Context(), p.ID, p.Name, cfg, nil, "", fingerprint); err != nil {
		return providerAccountSaveError(err, 0)
	}
	removeModelOAuthSetup(key)
	h.refreshProviderForAction(c.Request().Context(), *p)
	h.syncAccountUsage()
	return providerActionSaved(c)
}

func providerAccountSaveError(err error, fallbackStatus int) error {
	var conflict *persistence.ProviderAccountConflict
	if errors.As(err, &conflict) {
		return echo.NewHTTPError(http.StatusConflict, conflict.Error())
	}
	if fallbackStatus != 0 {
		return echo.NewHTTPError(fallbackStatus, err.Error())
	}
	return err
}

func (h *Handler) DeleteProvider(c echo.Context) error {
	if c.FormValue("confirm") != "remove" {
		return echo.NewHTTPError(400, "Confirm removal of this provider")
	}
	if err := h.llmConfigRepo.DeleteProviderConnection(c.Request().Context(), c.Param("id")); err != nil {
		return echo.NewHTTPError(409, err.Error())
	}
	h.broadcastProviderCatalog()
	h.syncAccountUsage()
	return providerActionSaved(c)
}
func (h *Handler) UpdateProviderKey(c echo.Context) error {
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 16384)
	p, err := h.llmConfigRepo.GetProviderConnection(c.Request().Context(), c.Param("id"))
	if err != nil {
		return err
	}
	if p == nil {
		return echo.NewHTTPError(404, "Provider not found")
	}
	cfg, err := h.llmConfigRepo.GetByID(c.Request().Context(), p.ConfigID)
	if err != nil {
		return err
	}
	if cfg == nil {
		return echo.NewHTTPError(404, "Provider not found")
	}
	if cfg.AuthMethod != models.AuthMethodAPIKey || cfg.PresetSlug == "openvibely" {
		return echo.NewHTTPError(400, "Reconnect this provider using OAuth")
	}
	key := strings.TrimSpace(c.FormValue("api_key"))
	if key == "" {
		return echo.NewHTTPError(400, "Enter the replacement API key")
	}
	cfg.APIKey = key
	if err = h.llmConfigRepo.Update(c.Request().Context(), cfg); err != nil {
		return err
	}
	h.refreshProviderForAction(c.Request().Context(), *p)
	return providerActionSaved(c)
}

// RefreshProviderCatalogs runs after the owning server's scheduled token refresh.
func (h *Handler) RefreshProviderCatalogs(ctx context.Context, startup bool) {
	// Inventory includes API-key-only providers. Existing user and organization
	// scopes take precedence over server maintenance.
	inventory := persistence.WithServerMaintenance(ctx)
	connections, err := h.llmConfigRepo.ListProviderConnections(inventory)
	if err != nil {
		return
	}
	for _, p := range connections {
		work := ctx
		if persistence.ServerMaintenance(inventory) {
			if p.OrgID == "" {
				continue
			}
			work = persistence.WithMaintenanceOrg(ctx, p.OrgID)
		}
		h.refreshProviderLater(work, p, startup)
	}
}
