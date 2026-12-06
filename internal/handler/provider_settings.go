package handler

import (
	"encoding/json"
	"github.com/labstack/echo/v4"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	geminiclient "github.com/openvibely/openvibely/pkg/gemini_client"
	"net/http"
	"strings"
)

type providerSettingsModel struct {
	CanDisableThinking          bool `json:"can_disable_thinking"`
	TemperatureNeedsThinkingOff bool `json:"temperature_needs_thinking_off"`
	ThinkingEnabled             bool `json:"thinking_enabled"`
	models.ProviderModelSettings
	Label               string   `json:"label"`
	IsDefault           bool     `json:"is_default"`
	SupportsTemperature bool     `json:"supports_temperature"`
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
	items := []providerSettingsModel{}
	for _, cfg := range configs {
		if cfg.ProviderConnectionID != p.ID || cfg.Model == "pending-discovery" {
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

		items = append(items, providerSettingsModel{CanDisableThinking: canDisable, TemperatureNeedsThinkingOff: needsOff, ThinkingEnabled: thinkingEnabled, ProviderModelSettings: models.ProviderModelSettings{Thinking: thinking, ID: cfg.ID, Temperature: cfg.Temperature, ContextWindow: cfg.ContextWindow, DefaultMaxTokens: cfg.DefaultMaxTokens, CompactionThreshold: cfg.CompactionThreshold, ReasoningEffort: cfg.ReasoningEffort, ServiceTier: cfg.ServiceTier, AutoStartTasks: cfg.AutoStartTasks, MaxWorkers: cfg.MaxWorkers, WorkerTimeout: cfg.WorkerTimeout}, Label: cfg.Model, IsDefault: cfg.IsDefault, SupportsTemperature: temperatureSupported, SupportsFast: cfg.SupportsFastMode(), Efforts: spec.ReasoningEfforts})
	}
	endpoint := anchor.BaseURL
	if anchor.Provider == models.ProviderOllama {
		endpoint = anchor.OllamaBaseURL
	}
	key := ""
	if anchor.AuthMethod == models.AuthMethodAPIKey && anchor.PresetSlug != "openvibely" {
		key = anchor.APIKey
	}
	accountType := "personal"
	if cfgType := geminiclient.OAuthAuthMethod(anchor.OAuthRefreshToken); anchor.Provider == models.ProviderGemini && cfgType == "gcp" {
		accountType = "business"
	}
	return c.JSON(200, map[string]any{"gemini_account_type": accountType, "name": p.Name, "api_key": key, "base_url": endpoint, "oauth_connection_id": anchor.OAuthConnectionID, "connected": anchor.HasValidOAuthToken(), "models": items})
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
	var edits []models.ProviderModelSettings
	if raw := c.FormValue("model_settings"); raw != "" {
		if err = json.Unmarshal([]byte(raw), &edits); err != nil {
			return echo.NewHTTPError(400, "Invalid model settings")
		}
	}
	for _, edit := range edits {
		model, err := h.llmConfigRepo.GetByID(ctx, edit.ID)
		if err != nil {
			return err
		}
		if model == nil || model.ProviderConnectionID != p.ID {
			return echo.NewHTTPError(400, "Model does not belong to this account")
		}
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
	}
	fingerprint := cfg.DiscoveryFingerprint()
	var changed *models.LLMConfig
	setupKey := ""
	if c.FormValue("oauth_setup_session") != "" {
		if cfg.AuthMethod != models.AuthMethodOAuth || c.FormValue("oauth_connection_id") != cfg.OAuthConnectionID {
			return echo.NewHTTPError(409, "Account selection changed")
		}
		setupKey, err = h.attachModelOAuthSetup(c, cfg)
		if err != nil {
			return err
		}
		changed = cfg
	}
	if cfg.AuthMethod == models.AuthMethodAPIKey && cfg.PresetSlug != "openvibely" && c.FormValue("api_key_changed") == "true" {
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
		if _, err = llmcustomauth.ValidateEndpoint(endpoint, true); err != nil {
			return echo.NewHTTPError(400, err.Error())
		}
		cfg.BaseURL = endpoint
		if cfg.Provider == models.ProviderOllama {
			cfg.OllamaBaseURL = endpoint
		}
		changed = cfg
	}
	if err = h.llmConfigRepo.SaveProviderSettings(ctx, p.ID, c.FormValue("name"), changed, edits, c.FormValue("default_id"), fingerprint); err != nil {
		return echo.NewHTTPError(400, err.Error())
	}
	if setupKey != "" {
		removeModelOAuthSetup(setupKey)
	}
	if changed != nil {
		h.refreshProviderForAction(ctx, *p)
	}
	h.syncAccountUsage()
	return providerActionSaved(c)
}
