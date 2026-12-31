package handler

import (
	"encoding/json"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/llm/contextlimits"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"net/http"
	"strings"
)

type providerSettingsModel struct {
	Defaults                    map[string]any `json:"defaults"`
	Effective                   map[string]any `json:"effective"`
	CanDisableThinking          bool           `json:"can_disable_thinking"`
	TemperatureNeedsThinkingOff bool           `json:"temperature_needs_thinking_off"`
	ThinkingEnabled             bool           `json:"thinking_enabled"`
	models.ProviderModelSettings
	Label               string   `json:"label"`
	IsDefault           bool     `json:"is_default"`
	SupportsTemperature bool     `json:"supports_temperature"`
	SupportsOutputLimit bool     `json:"supports_output_limit"`
	SupportsFast        bool     `json:"supports_fast"`
	Efforts             []string `json:"efforts"`
}

// Details are fetched only when opening the editor, never embedded in card HTML.
func (h *Handler) GetProviderSettings(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	ctx := c.Request().Context()
	p, err := h.llmConfigRepo.GetProviderConnection(ctx, c.Param("id"))
	if err != nil {
		return err
	}
	if p == nil {
		return echo.NewHTTPError(404)
	}
	anchor, err := h.llmConfigRepo.GetByID(ctx, p.ConfigID)
	if err != nil {
		return err
	}
	if anchor == nil {
		return echo.NewHTTPError(404)
	}
	configs, err := h.llmConfigRepo.List(ctx)
	if err != nil {
		return err
	}
	globalWorkers, err := h.workerRepo.GetMaxWorkers(ctx)
	if err != nil {
		return err
	}
	items := providerSettingsModels(configs, p.ID, globalWorkers)
	endpoint := anchor.BaseURL
	if anchor.Provider == models.ProviderOllama {
		endpoint = anchor.OllamaBaseURL
	}
	key := ""
	if anchor.AuthMethod == models.AuthMethodAPIKey && anchor.PresetSlug != "openvibely" {
		key = anchor.APIKey
	}
	accountLabel := p.Name
	if anchor.AuthMethod == models.AuthMethodOAuth && anchor.OAuthConnectionID != "" {
		connection, err := h.llmConfigRepo.GetOAuthConnectionByID(ctx, anchor.OAuthConnectionID)
		if err != nil {
			return err
		}
		if connection != nil && connection.ProviderDisplayName != "" {
			accountLabel = connection.ProviderDisplayName
		}
	}
	accountType := "personal"
	if anchor.Provider == models.ProviderGemini {
		accountType, err = h.savedGeminiAccountType(ctx, anchor)
		if err != nil {
			return err
		}
	}
	return c.JSON(200, map[string]any{"guest": anchor.IsManagedGuest(), "account_label": accountLabel, "auth_method": anchor.AuthMethod, "gemini_account_type": accountType, "name": p.Name, "api_key": key, "base_url": endpoint, "oauth_connection_id": anchor.OAuthConnectionID, "connected": anchor.HasValidOAuthToken(), "models": items})
}

func providerSettingsModels(configs []models.LLMConfig, connectionID string, globalWorkers int) []providerSettingsModel {
	items := []providerSettingsModel{}
	for _, cfg := range configs {
		if cfg.ProviderConnectionID != connectionID || cfg.Model == "pending-discovery" || !cfg.DiscoveryVisible {
			continue
		}
		spec, known := cfg.ModelSpec()
		temperatureSupported := !known || spec.SupportsTemperature
		if cfg.Provider == models.ProviderOllama || (cfg.Provider == models.ProviderOpenAICompatible && cfg.PresetSlug != "openvibely") {
			if metadata := cfg.DiscoveryMetadata(); metadata == nil || metadata.SupportsTemperature == nil {
				temperatureSupported = true
			}
		}
		caps := cfg.ManagedCapabilities()
		canDisable, needsOff, thinkingEnabled := false, false, false
		thinking := ""
		var extras struct {
			Reasoning struct {
				Enabled *bool `json:"enabled"`
			} `json:"reasoning"`
		}
		_ = json.Unmarshal([]byte(cfg.ExtraBodyJSON), &extras)
		if extras.Reasoning.Enabled != nil {
			thinking = "disabled"
			if *extras.Reasoning.Enabled {
				thinking = "enabled"
			}
		}
		if caps != nil {
			if caps.Reasoning != nil {
				canDisable = caps.Reasoning.CanDisable
				thinkingEnabled = cfg.ManagedThinkingEnabled(caps.Reasoning)
			}
			if caps.Temperature != nil {
				needsOff = caps.Temperature.RequiresThinkingDisabled
			}
		}

		baseline := cfg
		baseline.ContextWindow, baseline.DefaultMaxTokens, baseline.CompactionThreshold = 0, 0, 0
		baseline.ReasoningEffort, baseline.ServiceTier = "", ""
		limits, defaults := contextlimits.Resolve(cfg), contextlimits.Resolve(baseline)
		defaultThinking := "disabled"
		if caps != nil && caps.Reasoning != nil {
			baseline.ExtraBodyJSON = ""
			if baseline.ManagedThinkingEnabled(caps.Reasoning) {
				defaultThinking = "enabled"
			}
		}
		// Older saves could exceed time.Duration. Show the default used by the worker.
		if int64(cfg.WorkerTimeout) > models.MaxWorkerTimeoutSeconds {
			cfg.WorkerTimeout = 0
		}
		workers, timeout := cfg.MaxWorkers, cfg.WorkerTimeout
		if workers <= 0 {
			workers = globalWorkers
		}
		if timeout <= 0 {
			timeout = int(chatProcessingTimeout.Seconds())
		}
		tier := cfg.ServiceTier
		if tier == "" {
			tier = "default"
		}
		effectiveThinking := thinking
		if effectiveThinking == "" {
			effectiveThinking = defaultThinking
		}
		items = append(items, providerSettingsModel{Defaults: map[string]any{"context_window": defaults.EffectiveInputWindow, "default_max_tokens": defaults.EffectiveOutputCap, "compaction_threshold": defaults.TriggerLimit, "max_workers": globalWorkers, "worker_timeout": int(chatProcessingTimeout.Seconds()), "reasoning_effort": baseline.EffectiveEffort(), "service_tier": "default", "thinking": defaultThinking}, Effective: map[string]any{"context_window": limits.EffectiveInputWindow, "default_max_tokens": limits.EffectiveOutputCap, "compaction_threshold": limits.TriggerLimit, "max_workers": workers, "worker_timeout": timeout, "reasoning_effort": cfg.EffectiveEffort(), "service_tier": tier, "thinking": effectiveThinking}, CanDisableThinking: canDisable, TemperatureNeedsThinkingOff: needsOff, ThinkingEnabled: thinkingEnabled, ProviderModelSettings: models.ProviderModelSettings{Thinking: thinking, ID: cfg.ID, Temperature: cfg.Temperature, ContextWindow: cfg.ContextWindow, DefaultMaxTokens: cfg.DefaultMaxTokens, CompactionThreshold: cfg.CompactionThreshold, ReasoningEffort: cfg.ReasoningEffort, ServiceTier: cfg.ServiceTier, AutoStartTasks: cfg.AutoStartTasks, MaxWorkers: cfg.MaxWorkers, WorkerTimeout: cfg.WorkerTimeout}, Label: cfg.ModelLabel(), IsDefault: cfg.IsDefault, SupportsTemperature: temperatureSupported, SupportsOutputLimit: cfg.Provider == models.ProviderOpenAICompatible || cfg.Provider == models.ProviderOllama, SupportsFast: cfg.SupportsFastMode(), Efforts: spec.ReasoningEfforts})
	}
	return items
}

func (h *Handler) SaveProviderSettings(c echo.Context) error {
	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 1<<20)
	ctx := c.Request().Context()
	p, err := h.llmConfigRepo.GetProviderConnection(ctx, c.Param("id"))
	if err != nil {
		return err
	}
	if p == nil {
		return echo.NewHTTPError(404)
	}
	cfg, err := h.llmConfigRepo.GetByID(ctx, p.ConfigID)
	if err != nil {
		return err
	}
	if cfg == nil {
		return echo.NewHTTPError(404)
	}
	edits, err := h.providerModelEdits(c)
	if err != nil {
		return err
	}
	for _, edit := range edits {
		model, err := h.llmConfigRepo.GetByID(ctx, edit.ID)
		if err != nil {
			return err
		}
		if model == nil || model.ProviderConnectionID != p.ID {
			return echo.NewHTTPError(400, "Model does not belong to this account")
		}
		if err := validateProviderModelEdit(*model, edit); err != nil {
			return err
		}
	}
	fingerprint := cfg.DiscoveryFingerprint()
	oldAuth := cfg.AuthMethod
	requestedAuth := models.AuthMethod(c.FormValue("auth_method"))
	if requestedAuth == "" {
		requestedAuth = oldAuth
	}
	switching := requestedAuth != oldAuth
	if switching {
		if cfg.Provider != models.ProviderOpenAI && cfg.Provider != models.ProviderAnthropic && cfg.Provider != models.ProviderGemini {
			return echo.NewHTTPError(400, "Authentication cannot be changed for this provider")
		}
		if requestedAuth != models.AuthMethodOAuth && requestedAuth != models.AuthMethodAPIKey {
			return echo.NewHTTPError(400, "Invalid authentication method")
		}
		clearOAuthCredentials(cfg)
		cfg.OAuthConnectionID = ""
		cfg.APIKey = ""
		cfg.AuthMethod = requestedAuth
	}

	var changed *models.LLMConfig
	setupKey := ""
	if switching {
		changed = cfg
	}
	if switching && requestedAuth == models.AuthMethodOAuth && c.FormValue("oauth_setup_session") == "" {
		return echo.NewHTTPError(400, "Connect OAuth before saving")
	}
	if c.FormValue("oauth_setup_session") != "" {
		if cfg.IsManagedGuest() {
			configureManagedInference(cfg)
			cfg.OAuthConnectionID = c.FormValue("oauth_connection_id")
		}
		if cfg.AuthMethod != models.AuthMethodOAuth || (!switching && c.FormValue("oauth_connection_id") != cfg.OAuthConnectionID) {
			return echo.NewHTTPError(409, "Account selection changed")
		}
		if switching {
			cfg.OAuthConnectionID = c.FormValue("oauth_connection_id")
			if cfg.OAuthConnectionID == "new" {
				cfg.OAuthConnectionID = ""
			}
		}
		setupKey, err = h.attachModelOAuthSetup(c, cfg)
		if err != nil {
			return err
		}
		changed = cfg
	}
	if cfg.AuthMethod == models.AuthMethodAPIKey && cfg.PresetSlug != "openvibely" && (switching || c.FormValue("api_key_changed") == "true") {
		if strings.TrimSpace(c.FormValue("api_key")) == "" && (cfg.Provider == models.ProviderOpenAI || cfg.Provider == models.ProviderAnthropic || cfg.Provider == models.ProviderGemini) {
			return echo.NewHTTPError(400, "API key is required")
		}
		cfg.APIKey = c.FormValue("api_key")
		changed = cfg
	}
	if c.FormValue("endpoint_changed") == "true" {
		if cfg.PresetSlug == "openvibely" || (cfg.Provider != models.ProviderOpenAICompatible && cfg.Provider != models.ProviderOllama) {
			return echo.NewHTTPError(400, "This provider has a fixed endpoint")
		}
		endpoint := strings.TrimSpace(c.FormValue("base_url"))
		auth, err := llmcustomauth.ProviderConfig(*cfg)
		if err != nil {
			return echo.NewHTTPError(400, err.Error())
		}
		if _, err = llmcustomauth.ValidateEndpoint(endpoint, auth.AllowPrivateEndpoints); err != nil {
			return echo.NewHTTPError(400, err.Error())
		}
		cfg.BaseURL = endpoint
		if cfg.Provider == models.ProviderOllama {
			cfg.OllamaBaseURL = endpoint
		}
		changed = cfg
	}
	if err = h.llmConfigRepo.SaveProviderSettings(ctx, p.ID, c.FormValue("name"), changed, edits, c.FormValue("default_id"), fingerprint); err != nil {
		return providerAccountSaveError(err, http.StatusBadRequest)
	}
	h.broadcastProviderCatalog()
	if setupKey != "" {
		removeModelOAuthSetup(setupKey)
	}
	if changed != nil {
		h.refreshProviderForAction(ctx, *p)
	}
	h.syncAccountUsage()
	return providerActionSaved(c)
}

func (h *Handler) providerModelEdits(c echo.Context) ([]models.ProviderModelSettings, error) {
	var edits []models.ProviderModelSettings
	if raw := c.FormValue("model_settings"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &edits); err != nil {
			return nil, echo.NewHTTPError(400, "Invalid model settings")
		}
	}
	var highestLimit int
	for _, edit := range edits {
		highestLimit = max(highestLimit, edit.MaxWorkers)
	}
	if err := h.validateModelWorkerLimit(c.Request().Context(), highestLimit); err != nil {
		return nil, echo.NewHTTPError(http.StatusBadRequest, map[string]string{"code": "model_worker_limit", "message": err.Error()})
	}
	return edits, nil
}

func validateProviderModelEdit(model models.LLMConfig, edit models.ProviderModelSettings) error {
	if edit.ReasoningEffort != model.ReasoningEffort && edit.ReasoningEffort != "" {
		spec, _ := model.ModelSpec()
		valid := false
		for _, effort := range spec.ReasoningEfforts {
			if effort == edit.ReasoningEffort {
				valid = true
			}
		}
		if !valid {
			return echo.NewHTTPError(400, "Unsupported reasoning level")
		}
	}
	if edit.ServiceTier != model.ServiceTier && edit.ServiceTier != "" && edit.ServiceTier != "default" && !(edit.ServiceTier == "priority" && model.SupportsFastMode()) {
		return echo.NewHTTPError(400, "Unsupported speed setting")
	}
	return nil
}
