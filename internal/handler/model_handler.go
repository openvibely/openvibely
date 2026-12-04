package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/llm/contextlimits"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	llmmixture "github.com/openvibely/openvibely/internal/llm/mixture"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/modeldiscovery"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/pages"
)

const (
	openAICompatibleAPIKeyHeader           = "X-OpenAI-Compatible-API-Key"
	openAICompatibleAuthHeaderNameHeader   = "X-OpenAI-Compatible-Auth-Header-Name"
	openAICompatibleAuthHeaderPrefixHeader = "X-OpenAI-Compatible-Auth-Header-Prefix"
	openAICompatibleExtraHeadersHeader     = "X-OpenAI-Compatible-Extra-Headers"
	openAICompatibleModelsArrayPathHeader  = "X-OpenAI-Compatible-Models-Array-Path"
	openAICompatibleModelIDFieldHeader     = "X-OpenAI-Compatible-Model-ID-Field"
)

func modelCardListFilter(c echo.Context, page cardPageRequest) persistence.ModelCardListFilter {
	return persistence.ModelCardListFilter{
		Search:     page.Search,
		Provider:   allowlistedQuery(c, "provider", "", "openai", "anthropic", "gemini", "ollama", "openai_compatible", "mixture"),
		Default:    optionalBoolQuery(c, "default"),
		AuthStatus: allowlistedQuery(c, "auth_status", "", "connected", "not_connected", "not_required"),
		Kind:       allowlistedQuery(c, "kind", "", "direct", "mixture"),
		Sort:       allowlistedQuery(c, "sort", "name_asc", "name_asc", "name_desc", "provider"),
	}
}

func modelCardListState(projectID string, filter persistence.ModelCardListFilter) pages.CardListState {
	return pages.CardListState{
		ProjectID: projectID,
		Search:    filter.Search,
		Sort:      filter.Sort,
		Filters: map[string]string{
			"provider":    filter.Provider,
			"default":     optionalBoolString(filter.Default),
			"auth_status": filter.AuthStatus,
			"kind":        filter.Kind,
		},
	}
}

func (h *Handler) ListModels(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	ctx := c.Request().Context()
	page := h.parseCardPageRequest(c)
	ctx = c.Request().Context()
	filter := modelCardListFilter(c, page)
	agents, err := h.llmConfigRepo.ListCardsPageFiltered(ctx, page.PageSize+1, page.Offset, filter)
	if err != nil {
		applog.Infof("[handler] ListModels error: %v", err)
		return err
	}
	agents, hasMore := finishCardPage(c, agents, page.PageSize)

	// Build per-model worker utilization only for the rendered page.
	modelWorkerStats := make(map[string]int, len(agents))
	for _, agent := range agents {
		modelWorkerStats[agent.ID] = h.workerSvc.ModelRunning(agent.ID)
	}

	// Model dialogs still need a compact option list for reassigning defaults and
	// configuring mixtures. This is intentionally separate from the card page and
	// never hydrates provider credentials or request payloads.
	modelOptions, err := h.llmConfigRepo.ListModelCardOptions(ctx)
	if err != nil {
		applog.Infof("[handler] ListModels model options error: %v", err)
		return err
	}
	oauthConnections, err := h.llmConfigRepo.ListOAuthConnections(ctx, "")
	if err != nil {
		applog.Infof("[handler] ListModels OAuth connections error: %v", err)
		return err
	}

	currentProjectID, _ := h.getCurrentProjectID(c)
	listState := modelCardListState(currentProjectID, filter)
	return h.renderCardBrowserPage(
		c,
		currentProjectID,
		page,
		hasMore,
		pages.ModelsContentPageWithOAuthConnectionsAndState(agents, modelOptions, oauthConnections, modelWorkerStats, h.desktopMode, hasMore, listState),
		func(projects []models.Project, projectID string) templ.Component {
			return pages.ModelsPageWithOAuthConnectionsAndState(projects, projectID, agents, modelOptions, oauthConnections, modelWorkerStats, h.desktopMode, hasMore, listState)
		},
	)
}

type modelEditDetails struct {
	ID                      string             `json:"id"`
	Name                    string             `json:"name"`
	Provider                models.LLMProvider `json:"provider"`
	Model                   string             `json:"model"`
	ReasoningEffort         string             `json:"reasoning_effort"`
	ServiceTier             string             `json:"service_tier"`
	Temperature             float64            `json:"temperature"`
	IsDefault               bool               `json:"is_default"`
	APIKey                  string             `json:"api_key"`
	AuthMethod              models.AuthMethod  `json:"auth_method"`
	OAuthConnectionID       string             `json:"oauth_connection_id"`
	OAuthConnected          bool               `json:"oauth_connected"`
	OAuthNeedsReauth        bool               `json:"oauth_needs_reauth"`
	MaxWorkers              int                `json:"max_workers"`
	WorkerTimeout           int                `json:"worker_timeout"`
	OAuthClientID           string             `json:"oauth_client_id"`
	OAuthClientSecret       string             `json:"oauth_client_secret"`
	OAuthAuthorizeURL       string             `json:"oauth_authorize_url"`
	OAuthTokenURL           string             `json:"oauth_token_url"`
	OAuthScopes             string             `json:"oauth_scopes"`
	OllamaBaseURL           string             `json:"ollama_base_url"`
	BaseURL                 string             `json:"base_url"`
	Transport               string             `json:"transport"`
	PresetSlug              string             `json:"preset_slug"`
	ModelsURL               string             `json:"models_url"`
	AuthHeaderName          string             `json:"auth_header_name"`
	AuthHeaderValuePrefix   string             `json:"auth_header_value_prefix"`
	ExtraHeadersJSON        string             `json:"extra_headers_json"`
	ExtraBodyJSON           string             `json:"extra_body_json"`
	CustomAuthConfigJSON    string             `json:"custom_auth_config_json"`
	MixtureConfigJSON       string             `json:"mixture_config_json"`
	AutoStartTasks          bool               `json:"auto_start_tasks"`
	DefaultMaxTokens        int                `json:"default_max_tokens"`
	ContextWindow           int                `json:"context_window"`
	CompactionThreshold     int                `json:"compaction_threshold"`
	ProviderContextWindow   int                `json:"provider_context_window"`
	ProviderMaxOutputTokens int                `json:"provider_max_output_tokens"`
}

func (h *Handler) GetModelEditDetails(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	config, err := h.llmConfigRepo.GetByID(c.Request().Context(), c.Param("id"))
	if err != nil {
		return err
	}
	if config == nil {
		return echo.NewHTTPError(http.StatusNotFound, "model configuration not found")
	}
	connected := config.HasValidOAuthToken()
	details := modelEditDetails{
		ID: config.ID, Name: config.Name, Provider: config.Provider, Model: config.Model,
		ReasoningEffort: config.ReasoningEffort, ServiceTier: config.EffectiveServiceTier(), Temperature: config.Temperature,
		IsDefault: config.IsDefault, APIKey: config.APIKey, AuthMethod: config.AuthMethod,
		OAuthConnectionID: config.OAuthConnectionID,
		OAuthConnected:    connected, OAuthNeedsReauth: config.OAuthNeedsReauth,
		MaxWorkers: config.MaxWorkers, WorkerTimeout: config.WorkerTimeout,
		OAuthClientID: config.OAuthClientID, OAuthAuthorizeURL: config.OAuthAuthorizeURL,
		OAuthTokenURL: config.OAuthTokenURL, OAuthScopes: config.OAuthScopes,
		OllamaBaseURL: config.OllamaBaseURL, BaseURL: config.BaseURL,
		Transport: config.Transport, PresetSlug: config.PresetSlug, ModelsURL: config.ModelsURL,
		AuthHeaderName: config.AuthHeaderName, AuthHeaderValuePrefix: config.AuthHeaderValuePrefix,
		AutoStartTasks:   config.AutoStartTasks,
		DefaultMaxTokens: config.DefaultMaxTokens, ContextWindow: config.ContextWindow,
		CompactionThreshold:   config.CompactionThreshold,
		ProviderContextWindow: config.ProviderContextWindow, ProviderMaxOutputTokens: config.ProviderMaxOutputTokens,
	}
	if config.Provider == models.ProviderOpenAICompatible &&
		(strings.TrimSpace(config.PresetSlug) == "" || strings.EqualFold(config.PresetSlug, "custom")) {
		details.ExtraHeadersJSON = config.ExtraHeadersJSON
		details.ExtraBodyJSON = config.ExtraBodyJSON
		if config.AuthMethod == models.AuthMethodOAuth {
			details.OAuthClientSecret = config.OAuthClientSecret
			details.CustomAuthConfigJSON = config.CustomAuthConfigJSON
		}
	}
	if config.Provider == models.ProviderOpenAICompatible && config.PresetSlug == "openvibely" {
		details.ExtraBodyJSON = config.ExtraBodyJSON
	}
	if config.Provider == models.ProviderMixture {
		details.MixtureConfigJSON = config.MixtureConfigJSON
	}
	return c.JSON(http.StatusOK, details)
}

// resolveProviderAndAuth maps UI form values to DB provider and auth_method.
// The UI shows "Anthropic" and "OpenAI" as single providers with auth type sub-selection,
// while the DB stores provider and auth_method separately.
func resolveProviderAndAuth(provider, anthropicAuthType, openaiAuthType, authMethod string) (models.LLMProvider, models.AuthMethod) {
	if provider == string(models.ProviderMixture) {
		return models.ProviderMixture, models.AuthMethodAPIKey
	}
	if provider == string(models.ProviderOpenAICompatible) || isKnownOpenAICompatibleUIProvider(provider) {
		return models.ProviderOpenAICompatible, models.AuthMethodAPIKey
	}
	// Accept both "subscription" (legacy) and "oauth" (current) form values.
	// CLI auth is no longer a supported model transport, so legacy or absent
	// auth_method values normalize to OAuth for subscription-backed providers.
	if provider == "anthropic" && (anthropicAuthType == "subscription" || anthropicAuthType == "oauth") {
		am := models.AuthMethod(authMethod)
		if am != models.AuthMethodOAuth {
			am = models.AuthMethodOAuth
		}
		return models.ProviderAnthropic, am
	}
	if provider == "anthropic" {
		return models.ProviderAnthropic, models.AuthMethodAPIKey
	}
	if provider == "openai" && openaiAuthType == "api_key" {
		return models.ProviderOpenAI, models.AuthMethodAPIKey
	}
	// Accept both "subscription" (legacy) and "oauth" (current) form values.
	// CLI auth is no longer a supported model transport, so legacy or absent
	// auth_method values normalize to OAuth for subscription-backed providers.
	if provider == "openai" && (openaiAuthType == "subscription" || openaiAuthType == "oauth") {
		am := models.AuthMethod(authMethod)
		if am != models.AuthMethodOAuth {
			am = models.AuthMethodOAuth
		}
		return models.ProviderOpenAI, am
	}
	if provider == "openai" {
		return models.ProviderOpenAI, models.AuthMethodAPIKey
	}
	return models.LLMProvider(provider), models.AuthMethodAPIKey
}

func resolveFormProviderAndAuth(c ownerForm) (models.LLMProvider, models.AuthMethod) {
	if c.FormValue("provider") == "openai_compatible_openvibely" || c.FormValue("preset_slug") == "openvibely" {
		return models.ProviderOpenAICompatible, models.AuthMethodOAuth
	}
	if c.FormValue("provider") == string(models.ProviderGemini) {
		if c.FormValue("gemini_auth_type") == string(models.AuthMethodOAuth) {
			return models.ProviderGemini, models.AuthMethodOAuth
		}
		return models.ProviderGemini, models.AuthMethodAPIKey
	}
	return resolveProviderAndAuth(c.FormValue("provider"), c.FormValue("anthropic_auth_type"), c.FormValue("openai_auth_type"), c.FormValue("auth_method"))
}

func isKnownOpenAICompatibleUIProvider(provider string) bool {
	const prefix = "openai_compatible_"
	if !strings.HasPrefix(provider, prefix) {
		return false
	}
	switch strings.TrimPrefix(provider, prefix) {
	case "openvibely", "openrouter", "nvidia_nim", "vllm", "lm_studio", "sglang", "litellm", "deepinfra", "fireworks", "groq", "mistral", "cerebras", "together", "huggingface_router", "deepseek", "moonshot", "dashscope", "dashscope_intl", "alibaba_coding_plan", "zai_glm", "zai_coding_plan", "novita", "venice", "qianfan", "kilo_code", "arcee", "stepfun", "stepfun_step_plan", "gmi_cloud", "chutes", "tokenhub", "tokenhub_intl", "xiaomi_mimo", "inferrs", "ds4", "custom":
		return true
	default:
		return false
	}
}

func normalizeOpenAICompatibleTransport(transport string) string {
	transport = strings.TrimSpace(transport)
	if transport == "" {
		return "chat_completions"
	}
	return transport
}

func validateOpenAICompatibleBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("base URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid base URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("base URL must use http or https")
	}
	if u.Host == "" {
		return "", fmt.Errorf("base URL must include a host")
	}
	if u.Scheme == "http" && !isLocalOrPrivateHost(u.Hostname()) {
		return "", fmt.Errorf("plain http base URLs are only allowed for localhost or private development hosts")
	}
	return raw, nil
}

func isLocalOrPrivateHost(host string) bool {
	host = strings.TrimSpace(strings.TrimSuffix(host, "."))
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate()
}

type managedReasoningCapabilities = models.ReasoningCapabilities
type managedTemperatureCapabilities = models.TemperatureCapabilities

type openAICompatibleModelInfo struct {
	ID              string                          `json:"id"`
	ContextLength   int                             `json:"context_length,omitempty"`
	MaxOutputTokens int                             `json:"max_output_tokens,omitempty"`
	Reasoning       *managedReasoningCapabilities   `json:"reasoning,omitempty"`
	Temperature     *managedTemperatureCapabilities `json:"temperature,omitempty"`
}

type openAICompatibleModelsResponse struct {
	Models     []openAICompatibleModelInfo `json:"models"`
	TriedURLs  []string                    `json:"tried_urls"`
	ResolvedID string                      `json:"resolved_id,omitempty"`
}

var errCustomOAuthUnauthorized = errors.New("custom OAuth request unauthorized")

func openAICompatibleModelsURLs(baseURL, modelsURL string) ([]string, error) {
	var urls []string
	if strings.TrimSpace(modelsURL) != "" {
		u, err := validateOpenAICompatibleBaseURL(modelsURL)
		if err != nil {
			return nil, err
		}
		urls = append(urls, u)
		return urls, nil
	}
	base, err := validateOpenAICompatibleBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/models"
	urls = append(urls, u.String())

	basePath := strings.TrimRight(u.EscapedPath(), "/")
	if !strings.HasSuffix(basePath, "/v1/models") {
		v1, err := url.Parse(base)
		if err != nil {
			return nil, err
		}
		v1.Path = strings.TrimRight(v1.Path, "/") + "/v1/models"
		if v1.String() != urls[0] {
			urls = append(urls, v1.String())
		}
	}
	return urls, nil
}

func applyOpenAICompatibleForm(c ownerForm, agent *models.LLMConfig) error {
	if c.FormValue("provider") == "openai_compatible_openvibely" || c.FormValue("preset_slug") == "openvibely" {
		state := c.FormValue("managed_reasoning_state")
		switch state {
		case "", "pending", "supported", "unsupported":
		default:
			return fmt.Errorf("invalid managed reasoning state")
		}
		if err := applyManagedCapabilities(c, agent); err != nil {
			return err
		}
		savedBody := agent.ExtraBodyJSON
		configureManagedInference(agent)
		if err := applyManagedTemperature(c, agent, savedBody); err != nil {
			return err
		}
		if state == "unsupported" {
			agent.ReasoningEffort = ""
			return nil
		}
		// Hosted validates choices against model metadata; no local model-name rules.
		agent.ReasoningEffort = strings.ToLower(strings.TrimSpace(c.FormValue("reasoning_effort")))
		if len(agent.ReasoningEffort) > 64 {
			return fmt.Errorf("invalid managed reasoning effort")
		}
		// Only our structured thinking selection is persisted, never arbitrary managed extras.
		var previous struct {
			Reasoning struct {
				Enabled *bool `json:"enabled"`
			} `json:"reasoning"`
		}
		_ = json.Unmarshal([]byte(savedBody), &previous)
		enabled := previous.Reasoning.Enabled
		if mode, present := formValueIfPresent(c, "managed_thinking"); present {
			switch mode {
			case "":
				enabled = nil
			case "enabled":
				v := true
				enabled = &v
			case "disabled":
				v := false
				enabled = &v
			default:
				return fmt.Errorf("invalid thinking mode")
			}
		}
		if enabled != nil {
			extras := map[string]any{}
			_ = json.Unmarshal([]byte(agent.ExtraBodyJSON), &extras)
			extras["reasoning"] = map[string]any{"enabled": *enabled}
			body, _ := json.Marshal(extras)
			agent.ExtraBodyJSON = string(body)
		}
		return nil
	}
	agent.ModelCapabilitiesJSON = ""
	baseURL, err := validateOpenAICompatibleBaseURL(c.FormValue("base_url"))
	if err != nil {
		return err
	}
	agent.BaseURL = baseURL
	agent.Transport = normalizeOpenAICompatibleTransport(c.FormValue("transport"))
	agent.PresetSlug = strings.TrimSpace(c.FormValue("preset_slug"))
	if agent.PresetSlug == "" {
		agent.PresetSlug = "custom"
	}
	agent.ModelsURL = strings.TrimSpace(c.FormValue("models_url"))
	agent.AuthHeaderName = strings.TrimSpace(c.FormValue("auth_header_name"))
	agent.AuthHeaderValuePrefix = c.FormValue("auth_header_value_prefix")
	if raw, present := formValueIfPresent(c, "extra_headers_json"); present {
		agent.ExtraHeadersJSON = strings.TrimSpace(raw)
	} else if c.FormValue("clear_extra_headers") == "on" {
		agent.ExtraHeadersJSON = ""
	}
	if raw, present := formValueIfPresent(c, "extra_body_json"); present {
		agent.ExtraBodyJSON = strings.TrimSpace(raw)
	} else if c.FormValue("clear_extra_body") == "on" {
		agent.ExtraBodyJSON = ""
	}
	if !strings.EqualFold(agent.PresetSlug, "custom") {
		agent.AuthHeaderName = ""
		agent.AuthHeaderValuePrefix = ""
		agent.ExtraHeadersJSON = ""
		// Step 5 supports saved custom body fields alongside its preset controls.
		// Keep the exception scoped to the exact preset/model pair.
		if agent.PresetSlug != "stepfun" || agent.Model != "step-5" {
			agent.ExtraBodyJSON = ""
		}
	}
	if err := validateOpenAICompatibleRequestExtras(agent); err != nil {
		return err
	}
	cfg, err := llmcustomauth.ParseConfig(agent.CustomAuthConfigJSON)
	if err != nil {
		return err
	}
	cfg.Enabled = agent.AuthMethod == models.AuthMethodOAuth
	cfg.RefreshURL = strings.TrimSpace(c.FormValue("custom_refresh_url"))
	cfg.PKCE = c.FormValue("custom_oauth_pkce") == "on"
	cfg.TokenRequestFormat = strings.TrimSpace(c.FormValue("custom_token_request_format"))
	cfg.AccessTokenField = strings.TrimSpace(c.FormValue("custom_access_token_field"))
	cfg.RefreshTokenField = strings.TrimSpace(c.FormValue("custom_refresh_token_field"))
	cfg.ExpiresInField = strings.TrimSpace(c.FormValue("custom_expires_in_field"))
	cfg.AuthorizationMode = strings.TrimSpace(c.FormValue("custom_authorization_mode"))
	cfg.AccessTokenHeader = strings.TrimSpace(c.FormValue("custom_access_token_header"))
	cfg.AccessTokenPrefix = c.FormValue("custom_access_token_prefix")
	cfg.UserAgent = strings.TrimSpace(c.FormValue("custom_user_agent"))
	cfg.ProfileURL = strings.TrimSpace(c.FormValue("custom_profile_url"))
	cfg.ProfileInstancePath = strings.TrimSpace(c.FormValue("custom_profile_instance_path"))
	cfg.ProfileTeamPath = strings.TrimSpace(c.FormValue("custom_profile_team_path"))
	cfg.InstanceHeader = strings.TrimSpace(c.FormValue("custom_instance_header"))
	cfg.TeamHeader = strings.TrimSpace(c.FormValue("custom_team_header"))
	if secret, present := formValueIfPresent(c, "custom_signing_secret"); present {
		cfg.SigningSecret = secret
	} else if c.FormValue("custom_clear_signing_secret") == "on" {
		cfg.SigningSecret = ""
	}
	cfg.TimestampHeader = strings.TrimSpace(c.FormValue("custom_timestamp_header"))
	cfg.SignatureHeader = strings.TrimSpace(c.FormValue("custom_signature_header"))
	cfg.ModelsArrayPath = strings.TrimSpace(c.FormValue("custom_models_array_path"))
	cfg.ModelIDField = strings.TrimSpace(c.FormValue("custom_model_id_field"))
	cfg.StandardTokenFields = c.FormValue("custom_standard_token_fields") == "on"
	cfg.CallbackParameter = strings.TrimSpace(c.FormValue("custom_callback_parameter"))
	cfg.LocalCallbackHost = strings.TrimSpace(c.FormValue("custom_local_callback_host"))
	cfg.LocalCallbackPath = strings.TrimSpace(c.FormValue("custom_local_callback_path"))
	privateEndpointsRequested := c.FormValue("custom_allow_private_endpoints") == "on" ||
		openAICompatiblePresetUsesPrivateEndpoints(agent.PresetSlug)
	if privateEndpointsRequested && !llmcustomauth.PrivateEndpointPolicyEnabled() {
		return fmt.Errorf("private/local model endpoints are disabled by server policy")
	}
	cfg.AllowPrivateEndpoints = privateEndpointsRequested
	if _, err := llmcustomauth.ValidateEndpoint(baseURL, cfg.AllowPrivateEndpoints); err != nil {
		return fmt.Errorf("base URL: %w", err)
	}
	cfg.RefreshRequestFormat = strings.TrimSpace(c.FormValue("custom_refresh_request_format"))
	cfg.RefreshIncludeGrantType = c.FormValue("custom_refresh_include_grant_type") == "on"
	cfg.RefreshIncludeClient = c.FormValue("custom_refresh_include_client") == "on"
	if staticHeadersRaw, present := formValueIfPresent(c, "custom_static_headers_json"); present {
		if staticHeadersRaw = strings.TrimSpace(staticHeadersRaw); staticHeadersRaw == "" {
			cfg.StaticHeaders = nil
		} else if err := decodeStringMap(staticHeadersRaw, &cfg.StaticHeaders); err != nil {
			return fmt.Errorf("additional headers must be a JSON object of string values: %w", err)
		}
	} else if c.FormValue("custom_clear_static_headers") == "on" {
		cfg.StaticHeaders = nil
	}
	if authorizationParametersRaw, present := formValueIfPresent(c, "custom_authorization_parameters_json"); present {
		if authorizationParametersRaw = strings.TrimSpace(authorizationParametersRaw); authorizationParametersRaw == "" {
			cfg.AuthorizationParameters = nil
		} else if err := decodeStringMap(authorizationParametersRaw, &cfg.AuthorizationParameters); err != nil {
			return fmt.Errorf("authorization parameters must be a JSON object of string values: %w", err)
		}
	} else if c.FormValue("custom_clear_authorization_parameters") == "on" {
		cfg.AuthorizationParameters = nil
	}
	if err := applyOptionalSecretHeaderMap(c, "custom_token_headers_json", "custom_clear_token_headers", &cfg.TokenHeaders, "token endpoint headers"); err != nil {
		return err
	}
	if refreshParametersRaw, present := formValueIfPresent(c, "custom_refresh_parameters_json"); present {
		if refreshParametersRaw = strings.TrimSpace(refreshParametersRaw); refreshParametersRaw == "" {
			cfg.RefreshParameters = nil
		} else if err := decodeStringMap(refreshParametersRaw, &cfg.RefreshParameters); err != nil {
			return fmt.Errorf("refresh parameters must be a JSON object of string values: %w", err)
		}
	} else if c.FormValue("custom_clear_refresh_parameters") == "on" {
		cfg.RefreshParameters = nil
	}
	if err := applyOptionalSecretHeaderMap(c, "custom_refresh_headers_json", "custom_clear_refresh_headers", &cfg.RefreshHeaders, "refresh endpoint headers"); err != nil {
		return err
	}
	if agent.AuthMethod == models.AuthMethodOAuth {
		if err := validateCustomOAuthEndpoints(agent, cfg); err != nil {
			return err
		}
		if _, _, err := normalizeCustomOAuthLocalCallback(cfg); err != nil {
			return err
		}
	}
	agent.CustomAuthConfigJSON = llmcustomauth.MarshalConfig(cfg)
	if agent.AuthMethod != models.AuthMethodOAuth && strings.TrimSpace(agent.ModelsURL) != "" {
		if _, err := llmcustomauth.ValidateEndpoint(agent.ModelsURL, cfg.AllowPrivateEndpoints); err != nil {
			return fmt.Errorf("models URL: %w", err)
		}
	}
	return nil
}

func applyContextLimitForm(c ownerForm, agent *models.LLMConfig, mode modelFormMode) error {
	if raw, present := formValueIfPresent(c, "provider_context_window"); present {
		if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v >= 0 {
			agent.ProviderContextWindow = v
		}
	}
	if raw, present := formValueIfPresent(c, "provider_max_output_tokens"); present {
		if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v >= 0 {
			agent.ProviderMaxOutputTokens = v
		}
	}
	if raw, present := formValueIfPresent(c, "context_window"); present {
		if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v >= 0 {
			agent.ContextWindow = v
		}
	} else if mode == modelFormCreate {
		agent.ContextWindow = 0
	}
	if raw, present := formValueIfPresent(c, "compaction_threshold"); present {
		if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v >= 0 {
			agent.CompactionThreshold = v
		}
	} else if mode == modelFormCreate {
		agent.CompactionThreshold = 0
	}
	if raw, present := formValueIfPresent(c, "default_max_tokens"); present {
		if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v >= 0 {
			agent.DefaultMaxTokens = v
		}
	} else if mode == modelFormCreate {
		agent.DefaultMaxTokens = 0
	}
	return nil
}

func syncCatalogProviderLimits(agent *models.LLMConfig, previousModel string) {
	if agent == nil {
		return
	}
	if agent.Provider != models.ProviderOpenAI && agent.Provider != models.ProviderAnthropic && agent.Provider != models.ProviderGemini {
		return
	}
	if previousModel != "" && strings.EqualFold(strings.TrimSpace(previousModel), strings.TrimSpace(agent.Model)) {
		return
	}
	contextlimits.SyncProviderFromCatalog(agent)
}

func validateOpenAICompatibleRequestExtras(agent *models.LLMConfig) error {
	headers := map[string]string{}
	if agent.ExtraHeadersJSON != "" {
		if err := json.Unmarshal([]byte(agent.ExtraHeadersJSON), &headers); err != nil {
			return fmt.Errorf("additional request headers must be a JSON object of string values: %w", err)
		}
		if headers == nil {
			return fmt.Errorf("additional request headers must be a JSON object of string values")
		}
	}
	if agent.ExtraBodyJSON != "" {
		var body map[string]any
		if err := json.Unmarshal([]byte(agent.ExtraBodyJSON), &body); err != nil {
			return fmt.Errorf("additional request body must be a JSON object: %w", err)
		}
		if body == nil {
			return fmt.Errorf("additional request body must be a JSON object")
		}
	}
	cfg := llmcustomauth.Config{
		AccessTokenHeader: agent.GetAuthHeaderName(),
		AccessTokenPrefix: agent.GetAuthHeaderValuePrefix(),
		StaticHeaders:     headers,
	}
	if err := llmcustomauth.ValidateHeaders(cfg); err != nil {
		return err
	}
	return llmcustomauth.ValidateRequestHeaderValues(cfg, llmcustomauth.State{}, agent.APIKey)
}

func openAICompatiblePresetUsesPrivateEndpoints(preset string) bool {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "vllm", "lm_studio", "sglang", "litellm", "inferrs", "ds4":
		return true
	default:
		return false
	}
}

func applyOptionalSecretHeaderMap(c ownerForm, valueField, clearField string, target *map[string]string, label string) error {
	raw, present := formValueIfPresent(c, valueField)
	if present {
		if raw = strings.TrimSpace(raw); raw == "" {
			*target = nil
		} else if err := decodeStringMap(raw, target); err != nil {
			return fmt.Errorf("%s must be a JSON object of string values: %w", label, err)
		}
	} else if c.FormValue(clearField) == "on" {
		*target = nil
	}
	return nil
}

func decodeStringMap(raw string, target *map[string]string) error {
	var values map[string]string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return err
	}
	*target = values
	return nil
}

func validateCustomOAuthEndpoints(agent *models.LLMConfig, cfg llmcustomauth.Config) error {
	if err := llmcustomauth.ValidateAuthorizationParameters(cfg); err != nil {
		return err
	}
	if err := llmcustomauth.ValidateHeaders(cfg); err != nil {
		return err
	}
	endpoints := map[string]string{
		"base URL":      agent.BaseURL,
		"authorize URL": agent.OAuthAuthorizeURL,
		"token URL":     agent.OAuthTokenURL,
		"refresh URL":   cfg.RefreshURL,
		"profile URL":   cfg.ProfileURL,
		"models URL":    agent.ModelsURL,
	}
	for label, endpoint := range endpoints {
		if strings.TrimSpace(endpoint) == "" {
			continue
		}
		if _, err := llmcustomauth.ValidateEndpoint(endpoint, cfg.AllowPrivateEndpoints); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
	}
	return nil
}

func clearOpenAICompatibleFields(agent *models.LLMConfig) {
	agent.ModelCapabilitiesJSON = ""
	agent.BaseURL = ""
	agent.Transport = ""
	agent.PresetSlug = ""
	agent.ModelsURL = ""
	agent.AuthHeaderName = ""
	agent.AuthHeaderValuePrefix = ""
	agent.ExtraHeadersJSON = ""
	agent.ExtraBodyJSON = ""
	agent.DefaultMaxTokens = 0
	agent.TokenExchangeFormat = ""
	agent.TokenRefreshFormat = ""
	agent.CustomAuthConfigJSON = ""
	agent.CustomAuthStateJSON = ""
}

func clearOAuthCredentialState(agent *models.LLMConfig) {
	agent.OAuthAccessToken = ""
	agent.OAuthRefreshToken = ""
	agent.OAuthExpiresAt = 0
	agent.OAuthAccountID = ""
	agent.OAuthNeedsReauth = false
	agent.CustomAuthStateJSON = ""
}

func clearOAuthState(agent *models.LLMConfig) {
	clearOAuthCredentialState(agent)
	agent.OAuthClientID = ""
	agent.OAuthClientSecret = ""
	agent.OAuthAuthorizeURL = ""
	agent.OAuthTokenURL = ""
	agent.OAuthScopes = ""
}

func clearOAuthCredentials(agent *models.LLMConfig) {
	clearOAuthCredentialState(agent)
}

func oauthSecurityConfigChanged(before, after models.LLMConfig) bool {
	return before.BaseURL != after.BaseURL ||
		before.ModelsURL != after.ModelsURL ||
		before.OAuthClientID != after.OAuthClientID ||
		before.OAuthClientSecret != after.OAuthClientSecret ||
		before.OAuthAuthorizeURL != after.OAuthAuthorizeURL ||
		before.OAuthTokenURL != after.OAuthTokenURL ||
		before.OAuthScopes != after.OAuthScopes ||
		before.CustomAuthConfigJSON != after.CustomAuthConfigJSON
}

func parseMixtureConfigForm(c ownerForm) (llmmixture.Config, error) {
	raw := strings.TrimSpace(c.FormValue("mixture_config_json"))
	if raw != "" {
		return llmmixture.ParseConfig(raw)
	}
	cfg := llmmixture.DefaultConfig()
	cfg.Enabled = c.FormValue("mixture_enabled") != "" && c.FormValue("mixture_enabled") != "false" && c.FormValue("mixture_enabled") != "0"
	cfg.Aggregator = llmmixture.ModelSlot{AgentConfigID: strings.TrimSpace(c.FormValue("mixture_aggregator_id"))}
	if cfg.Enabled == false && c.FormValue("mixture_enabled") == "" {
		cfg.Enabled = true
	}
	form, err := c.FormParams()
	if err != nil {
		return cfg, err
	}
	for _, rawID := range form["mixture_reference_ids"] {
		for _, id := range strings.Split(rawID, ",") {
			id = strings.TrimSpace(id)
			if id != "" {
				cfg.ReferenceModels = append(cfg.ReferenceModels, llmmixture.ModelSlot{AgentConfigID: id})
			}
		}
	}
	if v, err := strconv.ParseFloat(c.FormValue("mixture_reference_temperature"), 64); err == nil {
		cfg.ReferenceTemperature = v
	}
	if v, err := strconv.ParseFloat(c.FormValue("mixture_aggregator_temperature"), 64); err == nil {
		cfg.AggregatorTemperature = v
	}
	if v, err := strconv.Atoi(c.FormValue("mixture_reference_timeout_seconds")); err == nil {
		cfg.ReferenceTimeoutSeconds = v
	}
	if v, err := strconv.Atoi(c.FormValue("mixture_max_reference_workers")); err == nil {
		cfg.MaxReferenceWorkers = v
	}
	return llmmixture.NormalizeConfig(cfg)
}

func (h *Handler) applyAndValidateMixtureForm(ctx context.Context, c ownerForm, agent *models.LLMConfig) error {
	cfg, err := parseMixtureConfigForm(c)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Aggregator.AgentConfigID) == "" {
		return fmt.Errorf("mixture aggregator is required")
	}
	if cfg.Enabled && len(cfg.ReferenceModels) == 0 {
		return fmt.Errorf("at least one reference model is required when mixture is enabled")
	}
	slots := make([]llmmixture.ModelSlot, 0, len(cfg.ReferenceModels)+1)
	slots = append(slots, cfg.Aggregator)
	slots = append(slots, cfg.ReferenceModels...)
	ids := make(map[string]struct{}, len(slots))
	for _, slot := range slots {
		id := strings.TrimSpace(slot.AgentConfigID)
		if id == "" {
			return fmt.Errorf("mixture model slot is missing a model")
		}
		if _, remote := remoteid.ServerOf(id); remote {
			return fmt.Errorf("mixture models must belong to this OV instance")
		}
		ids[id] = struct{}{}
	}
	configs, err := h.llmConfigRepo.GetByIDs(ctx, keysOfStringSet(ids))
	if err != nil {
		return err
	}
	populateSlot := func(slot *llmmixture.ModelSlot, role string) error {
		id := strings.TrimSpace(slot.AgentConfigID)
		cfg, ok := configs[id]
		if !ok || cfg == nil {
			return fmt.Errorf("%s model config not found", role)
		}
		if cfg.Provider == models.ProviderMixture {
			return fmt.Errorf("%s cannot use a mixture model", role)
		}
		if !isCallableMixtureSlot(*cfg) {
			return fmt.Errorf("%s model %q is not callable as a mixture slot", role, cfg.Name)
		}
		slot.Provider = string(cfg.Provider)
		slot.Model = cfg.Model
		if strings.TrimSpace(slot.Label) == "" {
			slot.Label = cfg.Name
		}
		return nil
	}
	if err := populateSlot(&cfg.Aggregator, "aggregator"); err != nil {
		return err
	}
	seenRefs := map[string]struct{}{}
	for i := range cfg.ReferenceModels {
		if err := populateSlot(&cfg.ReferenceModels[i], "reference"); err != nil {
			return err
		}
		id := strings.TrimSpace(cfg.ReferenceModels[i].AgentConfigID)
		if _, ok := seenRefs[id]; ok {
			return fmt.Errorf("duplicate reference model %q", cfg.ReferenceModels[i].Label)
		}
		seenRefs[id] = struct{}{}
	}
	normalized, err := llmmixture.NormalizeConfig(cfg)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	agent.MixtureConfigJSON = string(encoded)
	agent.Temperature = 0
	if strings.TrimSpace(agent.Model) == "" {
		agent.Model = "default"
	}
	agent.AuthMethod = models.AuthMethodAPIKey
	agent.APIKey = ""
	return nil
}

func isCallableMixtureSlot(cfg models.LLMConfig) bool {
	return cfg.IsCallableMixtureSlot()
}

func keysOfStringSet(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

type modelFormMode int

const (
	modelFormCreate modelFormMode = iota
	modelFormUpdate
)

type modelFormOptions struct {
	mode                         modelFormMode
	beforeProviderSpecificFields func()
}

func isModelValidationError(err error) bool {
	return errors.Is(err, persistence.ErrLLMConfigNameRequired) ||
		errors.Is(err, persistence.ErrLLMConfigNameDuplicate) ||
		errors.Is(err, persistence.ErrLLMConfigModelRequired)
}

func validateBrowserRunnableModelSlug(agent *models.LLMConfig) error {
	switch agent.Provider {
	case models.ProviderAnthropic, models.ProviderOpenAI, models.ProviderGemini, models.ProviderOpenAICompatible, models.ProviderOllama:
		if strings.TrimSpace(agent.Model) == "" {
			return persistence.ErrLLMConfigModelRequired
		}
	}
	if !models.BuiltInModelSupportedForAuth(agent.Provider, agent.Model, agent.AuthMethod) {
		return fmt.Errorf("model %q is no longer supported; select a supported model", agent.Model)
	}
	return nil
}

func (h *Handler) normalizeBrowserModelForm(ctx context.Context, c ownerForm, agent *models.LLMConfig, opts modelFormOptions) error {
	if (c.FormValue("provider") == "openai_compatible_openvibely" || c.FormValue("preset_slug") == "openvibely") && (c.FormValue("managed_reasoning_state") == "pending" || c.FormValue("managed_temperature_state") == "pending") {
		return fmt.Errorf("load the model list before saving; refresh to retry")
	}

	provider, authMethod := resolveFormProviderAndAuth(c)
	if provider == models.ProviderOpenAICompatible && c.FormValue("custom_auth_method") == string(models.AuthMethodOAuth) {
		authMethod = models.AuthMethodOAuth
	}

	normalizedName, err := h.llmConfigRepo.ValidateNameAvailable(ctx, c.FormValue("name"), agent.ID)
	if err != nil {
		return err
	}
	agent.Name = normalizedName
	agent.Provider = provider
	agent.AuthMethod = authMethod
	if agent.AuthMethod == models.AuthMethodOAuth && (agent.SupportsSharedOAuth() || (provider == models.ProviderOpenAICompatible && c.FormValue("preset_slug") == "openvibely")) {
		if connectionID, ok := formValueIfPresent(c, "oauth_connection_id"); ok {
			if connectionID == "new" {
				connectionID = ""
				clearOAuthCredentialState(agent)
				agent.OAuthConnectionName = ""
				agent.OAuthConfigRevision = 0
			}
			agent.OAuthConnectionID = strings.TrimSpace(connectionID)
		}
	}

	agent.Model = c.FormValue("model")
	if agent.Provider == models.ProviderOpenAI {
		if strings.TrimSpace(agent.Model) != "" && !supportedOpenAIModel(agent.Model, agent.AuthMethod) {
			return fmt.Errorf("model %q is unsupported for this connection; select a supported model before saving", agent.Model)
		}
		agent.Model = normalizeOpenAIModel(agent.Model)
	}
	if agent.Provider == models.ProviderAnthropic || agent.Provider == models.ProviderGemini {
		if spec, ok := models.LookupModel(agent.Provider, agent.Model); ok {
			agent.Model = spec.ID
		}
	}
	if tier, present := formValueIfPresent(c, "service_tier"); present {
		if !models.ValidServiceTier(*agent, tier) {
			return echo.NewHTTPError(http.StatusBadRequest, "unsupported service tier for selected model")
		}
		agent.ServiceTier = tier
	}
	if !models.ModelSupportsFastMode(agent.Provider, agent.Model) {
		agent.ServiceTier = ""
	}
	agent.ReasoningEffort = normalizeProviderReasoningEffort(agent.Provider, agent.Model, c.FormValue("reasoning_effort"))
	if agent.Provider == models.ProviderOpenAICompatible {
		agent.Model = strings.TrimSpace(agent.Model)
	}
	if temp, err := strconv.ParseFloat(c.FormValue("temperature"), 64); err == nil {
		agent.Temperature = temp
	}
	if c.FormValue("provider") != "openai_compatible_openvibely" && c.FormValue("preset_slug") != "openvibely" && !models.ModelSupportsTemperature(agent.Provider, agent.Model) {
		agent.Temperature = 0
	}
	agent.IsDefault = c.FormValue("is_default") == "on"
	agent.AutoStartTasks = c.FormValue("auto_start_tasks") == "on"
	if mw, err := strconv.Atoi(c.FormValue("model_max_workers")); err == nil {
		if mw < 0 {
			mw = 0
		}
		agent.MaxWorkers = mw
	}
	if wt, err := strconv.Atoi(c.FormValue("worker_timeout")); err == nil {
		if wt < 0 {
			wt = 0
		}
		agent.WorkerTimeout = wt
	}

	if opts.beforeProviderSpecificFields != nil {
		opts.beforeProviderSpecificFields()
	} else if opts.mode == modelFormCreate {
		agent.APIKey = c.FormValue("api_key")
	}

	applyModelOAuthForm(c, agent, opts.mode)

	if agent.Provider == models.ProviderOllama {
		agent.OllamaBaseURL = strings.TrimSpace(c.FormValue("ollama_base_url"))
		if customModel := strings.TrimSpace(c.FormValue("ollama_custom_model")); customModel != "" {
			agent.Model = customModel
		}
	} else {
		agent.OllamaBaseURL = ""
	}
	if agent.Provider == models.ProviderOpenAICompatible {
		if err := applyOpenAICompatibleForm(c, agent); err != nil {
			return err
		}
	} else {
		clearOpenAICompatibleFields(agent)
	}
	if agent.Provider == models.ProviderMixture {
		agent.OllamaBaseURL = ""
		if err := h.applyAndValidateMixtureForm(ctx, c, agent); err != nil {
			return err
		}
	} else {
		agent.MixtureConfigJSON = ""
	}
	if opts.mode == modelFormCreate && agent.Provider == "" {
		agent.Provider = models.ProviderAnthropic
	}
	if err := applyContextLimitForm(c, agent, opts.mode); err != nil {
		return err
	}
	if err := validateBrowserRunnableModelSlug(agent); err != nil {
		return err
	}
	return nil
}

func applyModelOAuthForm(c ownerForm, agent *models.LLMConfig, mode modelFormMode) {
	if (agent.Provider != models.ProviderOpenAI && agent.Provider != models.ProviderOpenAICompatible) || agent.AuthMethod != models.AuthMethodOAuth {
		return
	}
	if mode == modelFormCreate {
		agent.OAuthClientID = c.FormValue("oauth_client_id")
		agent.OAuthClientSecret = c.FormValue("oauth_client_secret")
		agent.OAuthAuthorizeURL = c.FormValue("oauth_authorize_url")
		agent.OAuthTokenURL = c.FormValue("oauth_token_url")
		agent.OAuthScopes = c.FormValue("oauth_scopes")
		return
	}
	if v, ok := formValueIfPresent(c, "oauth_client_id"); ok {
		agent.OAuthClientID = v
	}
	if v, ok := formValueIfPresent(c, "oauth_client_secret"); ok {
		agent.OAuthClientSecret = v
	} else if c.FormValue("clear_oauth_client_secret") == "on" {
		agent.OAuthClientSecret = ""
	}
	if v, ok := formValueIfPresent(c, "oauth_authorize_url"); ok {
		agent.OAuthAuthorizeURL = v
	}
	if v, ok := formValueIfPresent(c, "oauth_token_url"); ok {
		agent.OAuthTokenURL = v
	}
	if v, ok := formValueIfPresent(c, "oauth_scopes"); ok {
		agent.OAuthScopes = v
	}
}

func (h *Handler) mixturesUsingModel(ctx context.Context, modelID string) ([]string, error) {
	agents, err := h.llmConfigRepo.ListMixtureDefinitions(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, agent := range agents {
		if strings.TrimSpace(agent.MixtureConfigJSON) == "" {
			continue
		}
		cfg, err := llmmixture.ParseConfig(agent.MixtureConfigJSON)
		if err != nil {
			continue
		}
		if cfg.Aggregator.AgentConfigID == modelID {
			names = append(names, agent.Name)
			continue
		}
		for _, ref := range cfg.ReferenceModels {
			if ref.AgentConfigID == modelID {
				names = append(names, agent.Name)
				break
			}
		}
	}
	return names, nil
}

func (h *Handler) CreateModel(c echo.Context) error {

	if id := strings.TrimSpace(c.FormValue("model_config_id")); id != "" {
		applog.Infof("[handler] CreateModel received existing model_config_id=%s; updating instead", id)
		return h.updateModelByID(c, id)
	}

	a := &models.LLMConfig{}
	if err := h.normalizeBrowserModelForm(c.Request().Context(), c, a, modelFormOptions{mode: modelFormCreate}); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	setupKey, err := h.attachModelOAuthSetup(c, a)
	if err != nil {
		return err
	}

	syncCatalogProviderLimits(a, "")
	applog.Infof("[handler] CreateModel name=%q provider=%s model=%s auth_method=%s temp=%.1f default=%v",
		a.Name, a.Provider, a.Model, a.AuthMethod, a.Temperature, a.IsDefault)

	if err := h.llmConfigRepo.Create(c.Request().Context(), a); err != nil {
		applog.Infof("[handler] CreateModel error: %v", err)
		if errors.Is(err, persistence.ErrOAuthConnectionChanged) {
			return echo.NewHTTPError(http.StatusConflict, err.Error())
		}
		if isModelValidationError(err) {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		return err
	}
	if setupKey != "" {
		removeModelOAuthSetup(setupKey)
	}
	applog.Infof("[handler] CreateModel success id=%s", a.ID)
	h.syncAccountUsage()
	if h.workerSvc != nil {
		h.workerSvc.DispatchNext()
	}

	// The modal saves before opening OAuth without replacing its draft UI.
	if c.Request().Header.Get("Accept") == "application/json" {
		c.Response().Header().Set("Cache-Control", "no-store")
		return c.JSON(http.StatusOK, map[string]string{"id": a.ID, "oauth_connection_id": a.OAuthConnectionID})
	}
	// Return updated agents list for HTMX
	if isHTMX(c) {
		return h.renderRefreshedModels(c)
	}
	redirectURL := "/models"
	if projectID := c.QueryParam("project_id"); projectID != "" {
		redirectURL += "?project_id=" + url.QueryEscape(projectID)
	}
	return c.Redirect(http.StatusSeeOther, redirectURL)
}

func (h *Handler) UpdateModel(c echo.Context) error {
	return h.updateModelByID(c, c.Param("id"))
}

func (h *Handler) updateModelByID(c echo.Context, id string) error {

	applog.Infof("[handler] UpdateModel id=%s", id)

	agent, err := h.llmConfigRepo.GetByID(c.Request().Context(), id)
	if err != nil {
		applog.Infof("[handler] UpdateModel fetch error: %v", err)
		return err
	}
	if agent == nil {
		applog.Infof("[handler] UpdateModel not found id=%s", id)
		return echo.NewHTTPError(http.StatusNotFound, "agent not found")
	}
	previous := *agent
	previousModel := previous.Model

	if err := h.normalizeBrowserModelForm(c.Request().Context(), c, agent, modelFormOptions{
		mode: modelFormUpdate,
		beforeProviderSpecificFields: func() {
			providerOrAuthChanged := previous.Provider != agent.Provider || previous.AuthMethod != agent.AuthMethod
			if agent.Provider == models.ProviderOpenAICompatible && agent.AuthMethod == models.AuthMethodOAuth {
				agent.APIKey = ""
			} else if apiKey, ok := formValueIfPresent(c, "api_key"); ok && apiKey != "" {
				agent.APIKey = apiKey
			} else if providerOrAuthChanged {
				agent.APIKey = ""
			}

			// Provider/auth changes require reauthorization. Preserve OAuth state only for
			// same-provider OAuth edits such as model settings updates.
			if providerOrAuthChanged {
				if previous.Provider == models.ProviderOpenAICompatible && previous.AuthMethod == models.AuthMethodOAuth {
					agent.CustomAuthConfigJSON = ""
				}
				clearOAuthState(agent)
			}
		},
	}); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	syncCatalogProviderLimits(agent, previousModel)
	if previous.Provider == agent.Provider && previous.AuthMethod == models.AuthMethodOAuth &&
		agent.AuthMethod == models.AuthMethodOAuth && oauthSecurityConfigChanged(previous, *agent) {
		clearOAuthCredentials(agent)
	}

	setupKey, err := h.attachModelOAuthSetup(c, agent)
	if err != nil {
		return err
	}

	applog.Infof("[handler] UpdateModel id=%s name=%q model=%s auth_method=%s max_workers=%d", id, agent.Name, agent.Model, agent.AuthMethod, agent.MaxWorkers)
	if err := h.llmConfigRepo.Update(c.Request().Context(), agent); err != nil {
		applog.Infof("[handler] UpdateModel error: %v", err)
		if errors.Is(err, persistence.ErrOAuthConnectionChanged) {
			return echo.NewHTTPError(http.StatusConflict, err.Error())
		}
		if isModelValidationError(err) {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		return err
	}
	if setupKey != "" {
		removeModelOAuthSetup(setupKey)
	}
	applog.Infof("[handler] UpdateModel success id=%s", id)
	h.syncAccountUsage()
	if h.workerSvc != nil {
		h.workerSvc.DispatchNext()
	}

	// The modal saves before opening OAuth without replacing its draft UI.
	if c.Request().Header.Get("Accept") == "application/json" {
		c.Response().Header().Set("Cache-Control", "no-store")
		return c.JSON(http.StatusOK, map[string]string{"id": agent.ID, "oauth_connection_id": agent.OAuthConnectionID})
	}
	// Return updated agents list for HTMX
	if isHTMX(c) {
		return h.renderRefreshedModels(c)
	}
	redirectURL := "/models"
	if projectID := c.QueryParam("project_id"); projectID != "" {
		redirectURL += "?project_id=" + url.QueryEscape(projectID)
	}
	return c.Redirect(http.StatusSeeOther, redirectURL)
}

func (h *Handler) oauthConnectionActionResponse(c echo.Context) error {
	if isHTMX(c) {
		return h.renderRefreshedModels(c)
	}
	redirectURL := "/models"
	if projectID := strings.TrimSpace(c.QueryParam("project_id")); projectID != "" {
		redirectURL += "?project_id=" + url.QueryEscape(projectID)
	}
	return c.Redirect(http.StatusSeeOther, redirectURL)
}

func (h *Handler) RenameOAuthConnection(c echo.Context) error {
	request := c.Request()
	request.Body = http.MaxBytesReader(c.Response(), request.Body, 8<<10)
	if err := request.ParseForm(); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid OAuth account name")
	}
	name := strings.TrimSpace(request.PostFormValue("name"))
	if name == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "OAuth account name is required")
	}
	if len(name) > 200 {
		return echo.NewHTTPError(http.StatusBadRequest, "OAuth account name must be at most 200 characters")
	}
	if err := h.llmConfigRepo.RenameOAuthConnection(c.Request().Context(), c.Param("id"), name); err != nil {
		if errors.Is(err, persistence.ErrOAuthConnectionNotFound) {
			return echo.NewHTTPError(http.StatusNotFound, "OAuth account not found")
		}
		return err
	}
	return h.oauthConnectionActionResponse(c)
}

func (h *Handler) MoveModelsToOAuthConnection(c echo.Context) error {
	request := c.Request()
	request.Body = http.MaxBytesReader(c.Response(), request.Body, 64<<10)
	if err := request.ParseForm(); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid OAuth account move")
	}
	seen := make(map[string]struct{}, len(request.PostForm["model_ids"]))
	modelIDs := make([]string, 0, len(request.PostForm["model_ids"]))
	for _, modelID := range request.PostForm["model_ids"] {
		modelID = strings.TrimSpace(modelID)
		if _, remote := remoteid.ServerOf(modelID); remote {
			return echo.NewHTTPError(http.StatusBadRequest, "Manage remote models on their server's OV app.")
		}
		if modelID == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "model identifiers must not be empty")
		}
		if _, ok := seen[modelID]; ok {
			continue
		}
		seen[modelID] = struct{}{}
		modelIDs = append(modelIDs, modelID)
	}
	if len(modelIDs) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "select at least one model")
	}
	if len(modelIDs) > bulkDeleteMaxItems {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("at most %d models may be moved at once", bulkDeleteMaxItems))
	}
	if err := h.llmConfigRepo.MoveModelsToOAuthConnection(c.Request().Context(), modelIDs, c.Param("id")); err != nil {
		switch {
		case errors.Is(err, persistence.ErrOAuthConnectionNotFound):
			return echo.NewHTTPError(http.StatusNotFound, "OAuth account not found")
		case errors.Is(err, persistence.ErrOAuthConnectionInvalidMove):
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		default:
			return err
		}
	}
	h.syncAccountUsage()
	return h.oauthConnectionActionResponse(c)
}

func (h *Handler) DeleteOAuthConnection(c echo.Context) error {

	connection, err := h.llmConfigRepo.GetOAuthConnectionByID(c.Request().Context(), c.Param("id"))
	if err != nil {
		return err
	}
	if connection == nil {
		return echo.NewHTTPError(http.StatusNotFound, "OAuth account not found")
	}
	if connection.LinkedModels != 0 {
		return echo.NewHTTPError(http.StatusConflict, "OAuth account is still linked to models")
	}
	if err := h.llmConfigRepo.DeleteOAuthConnection(c.Request().Context(), connection.ID); err != nil {
		if errors.Is(err, persistence.ErrOAuthConnectionLinked) {
			return echo.NewHTTPError(http.StatusConflict, "OAuth account is still linked to models")
		}
		return err
	}
	return h.oauthConnectionActionResponse(c)
}

func (h *Handler) DisconnectModelOAuthConnection(c echo.Context) error {

	cfg, err := h.llmConfigRepo.GetByID(c.Request().Context(), c.Param("id"))
	if err != nil {
		return err
	}
	if cfg == nil {
		return echo.NewHTTPError(http.StatusNotFound, "model not found")
	}
	if cfg.OAuthConnectionID == "" || cfg.AuthMethod != models.AuthMethodOAuth || !cfg.SupportsSharedOAuth() {
		return echo.NewHTTPError(http.StatusBadRequest, "model does not use a shared OAuth account")
	}
	disconnected, err := h.llmConfigRepo.DisconnectLinkedOAuthConnection(c.Request().Context(), cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider)
	if err != nil {
		return err
	}
	if !disconnected {
		return echo.NewHTTPError(http.StatusConflict, "OAuth account changed; reload and try again")
	}
	h.syncAccountUsage()
	if isHTMX(c) {
		return h.renderRefreshedModels(c)
	}
	return c.Redirect(http.StatusSeeOther, "/models")
}

func (h *Handler) SetDefaultModel(c echo.Context) error {

	id := c.Param("id")
	applog.Infof("[handler] SetDefaultModel id=%s", id)

	agent, err := h.llmConfigRepo.GetByID(c.Request().Context(), id)
	if err != nil {
		applog.Infof("[handler] SetDefaultModel fetch error: %v", err)
		return err
	}
	if agent == nil {
		applog.Infof("[handler] SetDefaultModel not found id=%s", id)
		return echo.NewHTTPError(http.StatusNotFound, "agent not found")
	}
	if !models.BuiltInModelSupportedForAuth(agent.Provider, agent.Model, agent.AuthMethod) {
		return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("%s model %q is no longer supported; select a supported model", agent.Provider, agent.Model))
	}

	agent.IsDefault = true
	if err := h.llmConfigRepo.Update(c.Request().Context(), agent); err != nil {
		applog.Infof("[handler] SetDefaultModel update error: %v", err)
		return err
	}
	applog.Infof("[handler] SetDefaultModel success id=%s", id)
	if h.workerSvc != nil {
		h.workerSvc.DispatchNext()
	}

	// Return updated agents list for HTMX
	if isHTMX(c) {
		return h.renderRefreshedModels(c)
	}
	return c.Redirect(http.StatusSeeOther, "/models")
}

func (h *Handler) DeleteModelsBulk(c echo.Context) error {
	ids, err := decodeBulkIDs(c.Request().Body)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	for _, id := range ids {
		if _, remote := remoteid.ServerOf(id); remote {
			return echo.NewHTTPError(http.StatusBadRequest, "Manage remote models on their server's OV app.")
		}
	}
	if err := h.runCardBulk(c.Request().Context(), "models", "delete", "", ids); err != nil {
		return err
	}
	h.syncAccountUsage()
	if h.workerSvc != nil {
		h.workerSvc.DispatchNext()
	}
	return c.JSON(http.StatusOK, map[string]int{"deleted": len(ids)})
}

func (h *Handler) DeleteModel(c echo.Context) error {

	id := c.Param("id")
	applog.Infof("[handler] DeleteModel id=%s", id)
	ctx := c.Request().Context()

	// Fetch agent to check if it exists and if it's the default
	agent, err := h.llmConfigRepo.GetByID(ctx, id)
	if err != nil {
		applog.Infof("[handler] DeleteModel fetch error: %v", err)
		return err
	}
	if agent == nil {
		applog.Infof("[handler] DeleteModel not found id=%s", id)
		return echo.NewHTTPError(http.StatusNotFound, "agent not found")
	}

	if mixtures, err := h.mixturesUsingModel(ctx, id); err != nil {
		return err
	} else if len(mixtures) > 0 {
		msg := fmt.Sprintf("This model is used by %d mixtures: %s. Remove it from those mixtures before deleting.", len(mixtures), strings.Join(mixtures, ", "))
		return echo.NewHTTPError(http.StatusBadRequest, msg)
	}

	if agent.IsDefault {
		// If a new default is provided, validate and apply it before delete.
		// If not provided, repo delete logic will auto-promote another model when available.
		newDefaultID := c.QueryParam("new_default_id")
		if newDefaultID == "" {
			newDefaultID = c.FormValue("new_default_id")
		}
		if newDefaultID != "" {
			// Verify the new default exists and is not the model being deleted.
			newDefault, err := h.llmConfigRepo.GetByID(ctx, newDefaultID)
			if err != nil {
				applog.Infof("[handler] DeleteModel new default fetch error: %v", err)
				return err
			}
			if newDefault == nil || newDefaultID == id {
				applog.Infof("[handler] DeleteModel rejected: invalid new default id=%s", newDefaultID)
				return echo.NewHTTPError(http.StatusBadRequest, "Invalid new default model selection.")
			}
			if !models.BuiltInModelSupportedForAuth(newDefault.Provider, newDefault.Model, newDefault.AuthMethod) {
				return echo.NewHTTPError(http.StatusBadRequest, "This model is no longer supported. Select a supported model.")
			}
			if err := h.llmConfigRepo.TransferDefaultAndDelete(ctx, id, newDefaultID); err != nil {
				applog.Infof("[handler] DeleteModel transfer+delete error: %v", err)
				return err
			}
			applog.Infof("[handler] DeleteModel success: transferred default to %s, deleted %s", newDefaultID, id)
		} else {
			if err := h.llmConfigRepo.Delete(ctx, id); err != nil {
				applog.Infof("[handler] DeleteModel default delete error: %v", err)
				return err
			}
			applog.Infof("[handler] DeleteModel success: deleted default model id=%s (auto-reassigned when needed)", id)
		}
	} else {
		if err := h.llmConfigRepo.Delete(ctx, id); err != nil {
			applog.Infof("[handler] DeleteModel error: %v", err)
			return err
		}
		applog.Infof("[handler] DeleteModel success id=%s", id)
	}

	h.syncAccountUsage()
	if h.workerSvc != nil {
		h.workerSvc.DispatchNext()
	}

	// Return updated agents list for HTMX
	if isHTMX(c) {
		return h.renderRefreshedModels(c)
	}
	return c.Redirect(http.StatusSeeOther, "/models")
}

func (h *Handler) syncAccountUsage() {
	if h == nil || h.usageAnalyticsSvc == nil {
		return
	}
	h.usageAnalyticsSvc.SyncSharedAccountUsage()
}

func (h *Handler) renderRefreshedModels(c echo.Context) error {
	ctx := c.Request().Context()
	page := h.parseCardPageRequest(c)
	ctx = c.Request().Context()
	filter := modelCardListFilter(c, page)
	agents, err := h.llmConfigRepo.ListCardsPageFiltered(ctx, page.PageSize+1, page.Offset, filter)
	if err != nil {
		return err
	}
	agents, hasMore := finishCardPage(c, agents, page.PageSize)
	modelOptions, err := h.llmConfigRepo.ListModelCardOptions(ctx)
	if err != nil {
		return err
	}
	oauthConnections, err := h.llmConfigRepo.ListOAuthConnections(ctx, "")
	if err != nil {
		return err
	}
	if page.IsFragment {
		setCardPageResponse(c, hasMore)
	}
	projectID, _ := h.getCurrentProjectID(c)
	return render(c, http.StatusOK, pages.ModelsContentPageWithOAuthConnectionsAndState(agents, modelOptions, oauthConnections, h.buildModelWorkerStats(agents), h.desktopMode, hasMore, modelCardListState(projectID, filter)))
}

// buildModelWorkerStats returns a map of agent config ID -> running worker count.
func (h *Handler) buildModelWorkerStats(agents []models.LLMConfig) map[string]int {
	stats := make(map[string]int)
	for _, agent := range agents {
		stats[agent.ID] = h.workerSvc.ModelRunning(agent.ID)
	}
	return stats
}

func normalizeProviderReasoningEffort(provider models.LLMProvider, model, value string) string {
	switch provider {
	case models.ProviderOpenAI:
		return normalizeOpenAIReasoningEffort(model, value)
	case models.ProviderAnthropic:
		return models.NormalizeModelEffort(models.ProviderAnthropic, model, value)
	case models.ProviderOpenAICompatible:
		if strings.EqualFold(strings.TrimSpace(model), "qwen4-max") {
			switch effort := strings.ToLower(strings.TrimSpace(value)); effort {
			case "low", "high", "xhigh":
				return effort
			default:
				return "high"
			}
		}
		if models.IsGigaChat4(model) {
			effort := strings.ToLower(strings.TrimSpace(value))
			if models.ValidConversationEffort(models.LLMConfig{Provider: provider, Model: model}, effort) {
				return effort
			}
			return ""
		}
		if effort := normalizeKimiReasoningEffort(model, value); effort != "" {
			return effort
		}
		return normalizeGLMReasoningEffort(model, value)
	default:
		return ""
	}
}

func normalizeKimiReasoningEffort(model, value string) string {
	if !strings.EqualFold(strings.TrimSpace(model), "kimi-k3") {
		return ""
	}
	switch effort := strings.ToLower(strings.TrimSpace(value)); effort {
	case "low", "high", "max":
		return effort
	default:
		return ""
	}
}

func normalizeGLMReasoningEffort(model, value string) string {
	if !strings.EqualFold(strings.TrimSpace(model), "glm-5.2") {
		return ""
	}
	switch effort := strings.ToLower(strings.TrimSpace(value)); effort {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return effort
	default:
		return ""
	}
}

func normalizeOpenAIReasoningEffort(model, value string) string {
	effort := llmprompt.NormalizeReasoningEffortValue(value)
	if llmprompt.StringInSlice(effort, llmprompt.CodexSupportedReasoningEfforts(model)) {
		return effort
	}
	return ""
}

func formValueIfPresent(c ownerForm, key string) (string, bool) {
	formValues, err := c.FormParams()
	if err != nil {
		return "", false
	}
	values, ok := formValues[key]
	if !ok || len(values) == 0 {
		return "", false
	}
	return values[0], true
}

// ListOpenAICompatibleAvailableModels best-effort probes an OpenAI-compatible /models endpoint.
func (h *Handler) ListOpenAICompatibleAvailableModels(c echo.Context) error {
	var configured *models.LLMConfig
	if id := strings.TrimSpace(c.QueryParam("config_id")); id != "" {
		var err error
		configured, err = h.llmConfigRepo.GetByID(c.Request().Context(), id)
		if err != nil {
			return err
		}
		if configured == nil || configured.Provider != models.ProviderOpenAICompatible {
			return c.JSON(http.StatusNotFound, map[string]string{"error": "custom model configuration not found"})
		}
		if requested := strings.TrimSpace(c.QueryParam("base_url")); requested != "" && requested != strings.TrimSpace(configured.BaseURL) {
			return c.JSON(http.StatusConflict, map[string]string{"error": "save endpoint changes and reconnect before discovering models"})
		}
		if _, supplied := c.QueryParams()["models_url"]; supplied &&
			strings.TrimSpace(c.QueryParam("models_url")) != strings.TrimSpace(configured.ModelsURL) {
			return c.JSON(http.StatusConflict, map[string]string{"error": "save endpoint changes and reconnect before discovering models"})
		}
	}
	if connectionID := c.QueryParam("oauth_connection_id"); connectionID != "" {
		if c.QueryParam("preset") != "openvibely" || configured != nil || c.Request().Header.Get(modelOAuthSetupHeader) != "" {
			return echo.NewHTTPError(400, "Select one OpenVibely account.")
		}
		var err error
		configured, err = h.managedModelForConnection(c.Request().Context(), connectionID)
		if err != nil {
			return err
		}
	}
	if key := c.Request().Header.Get(modelOAuthSetupHeader); key != "" {
		if configured != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "Use either a saved model or a sign-in session.")
		}
		var err error
		configured, err = h.modelOAuthSetupConfig(key, true, c.Request().Context())
		if err != nil {
			return err
		}
		if c.QueryParam("base_url") != configured.BaseURL || c.QueryParam("models_url") != configured.ModelsURL {
			return echo.NewHTTPError(http.StatusConflict, "Connection settings changed. Connect OAuth again.")
		}
	}

	baseURL, modelsURL := c.QueryParam("base_url"), c.QueryParam("models_url")
	if configured != nil {
		baseURL, modelsURL = configured.BaseURL, configured.ModelsURL
	}
	if c.QueryParam("preset") == "openvibely" && configured == nil {
		configured = &models.LLMConfig{Provider: models.ProviderOpenAICompatible}
		configureManagedInference(configured)
		baseURL, modelsURL = configured.BaseURL, configured.ModelsURL
	}
	urls, err := openAICompatibleModelsURLs(baseURL, modelsURL)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	apiKey := strings.TrimSpace(c.Request().Header.Get(openAICompatibleAPIKeyHeader))
	if configured != nil && configured.PresetSlug == "openvibely" && configured.AuthMethod == models.AuthMethodAPIKey {
		_, apiKey = managedinference.WorkspaceCredential()
	}
	requestPrivate := c.QueryParam("allow_private") == "1" || strings.EqualFold(c.QueryParam("allow_private"), "true")
	if configured != nil {
		cfg, parseErr := llmcustomauth.ParseConfig(configured.CustomAuthConfigJSON)
		if parseErr != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": parseErr.Error()})
		}
		requestPrivate = cfg.AllowPrivateEndpoints || openAICompatiblePresetUsesPrivateEndpoints(configured.PresetSlug)
		if configured.AuthMethod == models.AuthMethodAPIKey &&
			strings.TrimSpace(c.Request().Header.Get(openAICompatibleAuthHeaderNameHeader)) != "" {
			live := *configured
			live.AuthHeaderName = strings.TrimSpace(c.Request().Header.Get(openAICompatibleAuthHeaderNameHeader))
			live.AuthHeaderValuePrefix = c.Request().Header.Get(openAICompatibleAuthHeaderPrefixHeader)
			if raw := strings.TrimSpace(c.Request().Header.Get(openAICompatibleExtraHeadersHeader)); raw != "" {
				live.ExtraHeadersJSON = raw
			}
			cfg.ModelsArrayPath = strings.TrimSpace(c.Request().Header.Get(openAICompatibleModelsArrayPathHeader))
			cfg.ModelIDField = strings.TrimSpace(c.Request().Header.Get(openAICompatibleModelIDFieldHeader))
			live.CustomAuthConfigJSON = llmcustomauth.MarshalConfig(cfg)
			if err := validateOpenAICompatibleRequestExtras(&live); err != nil {
				return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
			}
			configured = &live
		}
	} else if strings.TrimSpace(c.Request().Header.Get(openAICompatibleAuthHeaderNameHeader)) != "" {
		cfg := llmcustomauth.Config{
			ModelsArrayPath:       strings.TrimSpace(c.Request().Header.Get(openAICompatibleModelsArrayPathHeader)),
			ModelIDField:          strings.TrimSpace(c.Request().Header.Get(openAICompatibleModelIDFieldHeader)),
			AllowPrivateEndpoints: requestPrivate,
		}
		configured = &models.LLMConfig{
			Provider:              models.ProviderOpenAICompatible,
			AuthMethod:            models.AuthMethodAPIKey,
			APIKey:                apiKey,
			AuthHeaderName:        strings.TrimSpace(c.Request().Header.Get(openAICompatibleAuthHeaderNameHeader)),
			AuthHeaderValuePrefix: c.Request().Header.Get(openAICompatibleAuthHeaderPrefixHeader),
			ExtraHeadersJSON:      strings.TrimSpace(c.Request().Header.Get(openAICompatibleExtraHeadersHeader)),
			CustomAuthConfigJSON:  llmcustomauth.MarshalConfig(cfg),
		}
		if err := validateOpenAICompatibleRequestExtras(configured); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
	}
	discoveryCtx, cancelDiscovery := context.WithTimeout(c.Request().Context(), service.ModelDiscoveryTimeout)
	defer cancelDiscovery()
	if key := c.Request().Header.Get(modelOAuthSetupHeader); key != "" {
		discoveryCtx = context.WithValue(discoveryCtx, modelOAuthSetupContextKey{}, key)
	}
	client := llmcustomauth.NewHTTPClient(service.ModelDiscoveryTimeout, requestPrivate)
	discoveryKey := apiKey
	if configured != nil && discoveryKey == "" {
		discoveryKey = configured.APIKey
	}
	modelsFound, tried, lastErr := h.discoverOpenAICompatibleModels(discoveryCtx, client, urls, discoveryKey, configured)
	if lastErr == nil {
		response := openAICompatibleModelsResponse{Models: modelsFound, TriedURLs: tried}
		if len(modelsFound) == 1 {
			response.ResolvedID = modelsFound[0].ID
		}
		return c.JSON(http.StatusOK, response)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no model discovery URLs were available")
	}
	applog.Infof("[handler] ListOpenAICompatibleAvailableModels error: %v", lastErr)
	return c.JSON(http.StatusBadGateway, map[string]any{"error": lastErr.Error(), "tried_urls": tried})
}

type openAICompatibleDiscoveryResult struct {
	models []openAICompatibleModelInfo
	err    error
}

func (h *Handler) discoverOpenAICompatibleModels(ctx context.Context, client *http.Client, urls []string, apiKey string, configured *models.LLMConfig) ([]openAICompatibleModelInfo, []string, error) {
	if len(urls) == 0 {
		return nil, nil, fmt.Errorf("no model discovery URLs were available")
	}
	if len(urls) == 1 || (configured != nil && configured.AuthMethod == models.AuthMethodOAuth) {
		return h.discoverOpenAICompatibleModelsSequential(ctx, client, urls, apiKey, configured)
	}

	racingCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan openAICompatibleDiscoveryResult, len(urls))
	for _, modelsURL := range urls {
		modelsURL := modelsURL
		go func() {
			modelsFound, err := h.fetchOpenAICompatibleDiscoveryURL(racingCtx, client, modelsURL, apiKey, configured)
			results <- openAICompatibleDiscoveryResult{models: modelsFound, err: err}
		}()
	}

	var lastErr error
	for remaining := len(urls); remaining > 0; remaining-- {
		select {
		case result := <-results:
			if result.err == nil {
				cancel()
				return result.models, append([]string(nil), urls...), nil
			}
			lastErr = result.err
		case <-ctx.Done():
			cancel()
			if lastErr != nil {
				return nil, append([]string(nil), urls...), lastErr
			}
			return nil, append([]string(nil), urls...), ctx.Err()
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("model discovery failed")
	}
	return nil, append([]string(nil), urls...), lastErr
}

func (h *Handler) discoverOpenAICompatibleModelsSequential(ctx context.Context, client *http.Client, urls []string, apiKey string, configured *models.LLMConfig) ([]openAICompatibleModelInfo, []string, error) {
	tried := make([]string, 0, len(urls))
	var lastErr error
	for _, modelsURL := range urls {
		tried = append(tried, modelsURL)
		modelsFound, err := h.fetchOpenAICompatibleDiscoveryURL(ctx, client, modelsURL, apiKey, configured)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, tried, lastErr
			}
			continue
		}
		return modelsFound, tried, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no model discovery URLs were available")
	}
	return nil, tried, lastErr
}

func (h *Handler) fetchOpenAICompatibleDiscoveryURL(ctx context.Context, client *http.Client, modelsURL string, apiKey string, configured *models.LLMConfig) ([]openAICompatibleModelInfo, error) {
	if configured != nil && configured.AuthMethod == models.AuthMethodOAuth {
		modelsFound, err := h.fetchCustomOpenAICompatibleModels(ctx, client, modelsURL, *configured)
		if errors.Is(err, errCustomOAuthUnauthorized) {
			if configured.ID == "" {
				return nil, fmt.Errorf("sign-in expired; connect OAuth again")
			}
			if refreshErr := h.refreshCustomCompatibleOAuth(ctx, configured, client, configured.OAuthAccessToken); refreshErr == nil {
				modelsFound, err = h.fetchCustomOpenAICompatibleModels(ctx, client, modelsURL, *configured)
			} else {
				err = refreshErr
			}
		}
		return modelsFound, err
	}
	return fetchOpenAICompatibleModels(ctx, client, modelsURL, apiKey, configured)
}

func (h *Handler) refreshCustomCompatibleOAuth(ctx context.Context, agent *models.LLMConfig, client *http.Client, tokenUsed string) error {
	if agent == nil {
		return fmt.Errorf("custom OAuth token cannot be refreshed")
	}
	tokens, err := llmcustomauth.CoordinatedRefreshDistributed(
		ctx,
		fmt.Sprintf("%s:%s:%s:%d", agent.Provider, agent.ID, agent.OAuthConnectionID, agent.OAuthConfigRevision),
		h.llmConfigRepo,
		agent.ID,
		func() (llmcustomauth.TokenSet, bool, error) {
			current, loadErr := h.currentCustomOAuthConfig(ctx, *agent)
			if loadErr != nil {
				return llmcustomauth.TokenSet{}, false, loadErr
			}
			if current == nil {
				return llmcustomauth.TokenSet{}, false, fmt.Errorf("custom model configuration not found")
			}
			if tokenUsed != "" && current.OAuthAccessToken != "" && current.OAuthAccessToken != tokenUsed {
				return llmcustomauth.TokenSet{
					AccessToken: current.OAuthAccessToken, RefreshToken: current.OAuthRefreshToken, ExpiresAt: current.OAuthExpiresAt,
				}, true, nil
			}
			return llmcustomauth.TokenSet{}, false, nil
		},
		func() (llmcustomauth.TokenSet, error) {
			current, loadErr := h.currentCustomOAuthConfig(ctx, *agent)
			if loadErr != nil {
				return llmcustomauth.TokenSet{}, loadErr
			}
			if current == nil {
				return llmcustomauth.TokenSet{}, fmt.Errorf("custom model configuration not found")
			}
			if strings.TrimSpace(current.OAuthRefreshToken) == "" {
				return llmcustomauth.TokenSet{}, fmt.Errorf("custom OAuth token cannot be refreshed")
			}
			if tokenUsed != "" && current.OAuthAccessToken != "" && current.OAuthAccessToken != tokenUsed {
				return llmcustomauth.TokenSet{
					AccessToken: current.OAuthAccessToken, RefreshToken: current.OAuthRefreshToken, ExpiresAt: current.OAuthExpiresAt,
				}, nil
			}
			cfg, parseErr := llmcustomauth.ParseConfig(current.CustomAuthConfigJSON)
			if parseErr != nil {
				return llmcustomauth.TokenSet{}, parseErr
			}
			safeClient := llmcustomauth.NewHTTPClient(client.Timeout, cfg.AllowPrivateEndpoints)
			refreshed, refreshErr := llmcustomauth.Refresh(ctx, safeClient, cfg, current.OAuthRefreshToken, llmcustomauth.RefreshOptions{
				ClientID: current.OAuthClientID, ClientSecret: current.OAuthClientSecret,
			})
			if refreshErr != nil {
				return llmcustomauth.TokenSet{}, llmcustomauth.PersistRefreshFailure(ctx, h.llmConfigRepo, *current, refreshErr)
			}
			var updated bool
			var persistErr error
			if current.OAuthConnectionID != "" {
				updated, persistErr = h.llmConfigRepo.UpdateLinkedOAuthConnectionTokensIfRevision(ctx, current.ID, current.OAuthConnectionID, current.OAuthConfigRevision, current.Provider, refreshed.AccessToken, refreshed.RefreshToken, refreshed.ExpiresAt)
			} else {
				updated, persistErr = h.llmConfigRepo.UpdateCustomOAuthTokensIfRevision(ctx, current.ID, current.OAuthConfigRevision, refreshed.AccessToken, refreshed.RefreshToken, refreshed.ExpiresAt)
			}
			if persistErr != nil {
				return llmcustomauth.TokenSet{}, persistErr
			}
			if !updated {
				return llmcustomauth.TokenSet{}, fmt.Errorf("custom OAuth configuration changed during token refresh")
			}
			return refreshed, nil
		},
	)
	if err != nil {
		return err
	}
	if _, err := h.currentCustomOAuthConfig(ctx, *agent); err != nil {
		return err
	}
	if err := h.saveManagedAccountID(ctx, agent, tokens.AccountID); err != nil {
		return err
	}
	agent.OAuthAccessToken = tokens.AccessToken
	agent.OAuthRefreshToken = tokens.RefreshToken
	agent.OAuthExpiresAt = tokens.ExpiresAt
	return nil
}

func (h *Handler) fetchCustomOpenAICompatibleModels(ctx context.Context, client *http.Client, modelsURL string, agent models.LLMConfig) ([]openAICompatibleModelInfo, error) {
	current, err := h.currentCustomOAuthConfig(ctx, agent)
	if err != nil {
		return nil, err
	}
	agent = *current
	cfg, err := llmcustomauth.ParseConfig(agent.CustomAuthConfigJSON)
	if err != nil {
		return nil, err
	}
	if _, err := llmcustomauth.ValidateEndpoint(modelsURL, cfg.AllowPrivateEndpoints); err != nil {
		return nil, err
	}
	client = llmcustomauth.NewHTTPClient(client.Timeout, cfg.AllowPrivateEndpoints)
	state, err := llmcustomauth.ParseState(agent.CustomAuthStateJSON)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil, err
	}
	if err := applyOpenAICompatibleExtraHeaders(req, agent.ExtraHeadersJSON); err != nil {
		return nil, err
	}
	if err := llmcustomauth.PrepareRequest(req, nil, cfg, state, agent.OAuthAccessToken); err != nil {
		return nil, err
	}
	resp, err := modeldiscovery.Do(client, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, errCustomOAuthUnauthorized
		}
		return nil, fmt.Errorf("%s returned %d %s", modelsURL, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	var payload any
	if err := llmcustomauth.DecodeMetadataJSON(resp.Body, &payload, "models response"); err != nil {
		return nil, err
	}
	return enrichOpenAICompatibleModels(payload, cfg), nil
}

func (h *Handler) currentCustomOAuthConfig(ctx context.Context, snapshot models.LLMConfig) (*models.LLMConfig, error) {
	if key, ok := ctx.Value(modelOAuthSetupContextKey{}).(string); ok && snapshot.ID == "" {
		return h.modelOAuthSetupConfig(key, true, ctx)
	}
	if snapshot.ID == "" && snapshot.SupportsSharedOAuth() && snapshot.OAuthConnectionID != "" {
		current, err := h.managedModelForConnection(ctx, snapshot.OAuthConnectionID)
		if err != nil {
			return nil, err
		}
		if current.OAuthConfigRevision != snapshot.OAuthConfigRevision {
			return nil, fmt.Errorf("OpenVibely account changed; reload model discovery")
		}
		if current.OAuthNeedsReauth {
			return nil, llmcustomauth.ErrReauthenticationRequired
		}
		return current, nil
	}
	current, err := h.llmConfigRepo.GetByID(ctx, snapshot.ID)
	if err != nil {
		return nil, err
	}
	if current == nil || current.Provider != models.ProviderOpenAICompatible || current.AuthMethod != models.AuthMethodOAuth {
		return nil, fmt.Errorf("custom OAuth model configuration is no longer available")
	}
	if current.OAuthConfigRevision != snapshot.OAuthConfigRevision || current.OAuthConnectionID != snapshot.OAuthConnectionID {
		return nil, fmt.Errorf("custom OAuth configuration changed before model discovery")
	}
	if current.OAuthNeedsReauth {
		return nil, llmcustomauth.ErrReauthenticationRequired
	}
	return current, nil
}

func fetchOpenAICompatibleModels(ctx context.Context, client *http.Client, modelsURL, apiKey string, configured *models.LLMConfig) ([]openAICompatibleModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(apiKey) != "" {
		headerName, prefix := "Authorization", "Bearer "
		if configured != nil {
			headerName = configured.GetAuthHeaderName()
			prefix = configured.GetAuthHeaderValuePrefix()
		}
		req.Header.Set(headerName, prefix+strings.TrimSpace(apiKey))
	}
	if configured != nil {
		if err := applyOpenAICompatibleExtraHeaders(req, configured.ExtraHeadersJSON); err != nil {
			return nil, err
		}
	}
	resp, err := modeldiscovery.Do(client, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil, fmt.Errorf("%s returned %d %s", modelsURL, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	if configured == nil {
		return decodeOpenAICompatibleModels(resp.Body)
	}
	cfg, err := llmcustomauth.ParseConfig(configured.CustomAuthConfigJSON)
	if err != nil {
		return nil, err
	}
	var payload any
	if err := llmcustomauth.DecodeMetadataJSON(resp.Body, &payload, "models response"); err != nil {
		return nil, err
	}
	return enrichOpenAICompatibleModels(payload, cfg), nil
}

func applyOpenAICompatibleExtraHeaders(req *http.Request, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var headers map[string]string
	if err := json.Unmarshal([]byte(raw), &headers); err != nil {
		return fmt.Errorf("decode model discovery headers: %w", err)
	}
	cfg := llmcustomauth.Config{StaticHeaders: headers}
	if err := llmcustomauth.ValidateHeaders(cfg); err != nil {
		return err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	return nil
}

func decodeOpenAICompatibleModels(body io.Reader) ([]openAICompatibleModelInfo, error) {
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := llmcustomauth.DecodeMetadataJSON(body, &payload, "models response"); err != nil {
		return nil, err
	}
	models := make([]openAICompatibleModelInfo, 0, len(payload.Data))
	for _, item := range payload.Data {
		id, limits := service.ParseOpenAICompatibleModelEntry(item)
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		reasoning := decodeManagedReasoningCapabilities(item["reasoning"])
		models = append(models, openAICompatibleModelInfo{
			Reasoning:   reasoning,
			Temperature: decodeManagedTemperatureCapabilities(item["temperature"]),
			ID:          id, ContextLength: limits.ContextLength, MaxOutputTokens: limits.MaxOutput,
		})
	}
	return models, nil
}

func decodeManagedReasoningCapabilities(raw any) *managedReasoningCapabilities {
	if raw == nil {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var caps *managedReasoningCapabilities
	if json.Unmarshal(data, &caps) != nil {
		return nil
	}
	return caps
}

func enrichOpenAICompatibleModels(payload any, cfg llmcustomauth.Config) []openAICompatibleModelInfo {
	var out []openAICompatibleModelInfo
	for _, entry := range llmcustomauth.ExtractModels(payload, cfg) {
		_, limits := service.ParseOpenAICompatibleModelEntry(entry.Metadata)
		out = append(out, openAICompatibleModelInfo{
			Reasoning:   decodeManagedReasoningCapabilities(entry.Metadata["reasoning"]),
			Temperature: decodeManagedTemperatureCapabilities(entry.Metadata["temperature"]),
			ID:          entry.ID, ContextLength: limits.ContextLength, MaxOutputTokens: limits.MaxOutput,
		})
	}
	return out
}

func (h *Handler) ListOllamaAvailableModels(c echo.Context) error {
	baseURL := c.QueryParam("base_url")
	if baseURL == "" {
		baseURL = "http://localhost:11434"
	}

	discovered, err := actOllamaDiscovery(h, c.Request().Context(), ollamaDiscoveryArgs{ModelID: c.QueryParam("config_id"), BaseURL: baseURL})
	models := discovered.Models
	if err != nil {
		applog.Infof("[handler] ListOllamaAvailableModels error: %v", err)
		var reconnect reconnectError
		var httpErr *echo.HTTPError
		if errors.As(err, &reconnect) || errors.As(err, &httpErr) {
			return err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return c.JSON(http.StatusGatewayTimeout, map[string]string{"error": "Ollama model discovery timed out. Check the server connection."})
		}
		return c.JSON(http.StatusBadGateway, map[string]string{"error": err.Error()})
	}

	return c.JSON(http.StatusOK, models)
}

func supportedOpenAIModel(value string, auth models.AuthMethod) bool {
	model := normalizeOpenAIModel(value)
	if model == "" {
		return false
	}
	spec, ok := models.LookupModel(models.ProviderOpenAI, model)
	if !ok {
		return false
	}
	if auth == models.AuthMethodAPIKey {
		return true
	}
	return auth == models.AuthMethodOAuth && spec.SupportsOAuth
}

func normalizeOpenAIModel(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	if spec, ok := models.LookupModel(models.ProviderOpenAI, trimmed); ok {
		return spec.ID
	}
	return ""
}

// DetectOllamaContext returns transient active-window metadata for the model modal.
func (h *Handler) DetectOllamaContext(c echo.Context) error {
	discovered, err := actOllamaDiscovery(h, c.Request().Context(), ollamaDiscoveryArgs{ModelID: c.QueryParam("config_id"), BaseURL: c.QueryParam("base_url"), Model: c.QueryParam("model"), Metadata: true})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, discovered.Metadata)
}

func (h *Handler) deleteModels(ctx context.Context, ids []string, checkOnly bool) error {
	configs, err := h.llmConfigRepo.GetByIDs(ctx, ids)
	if err != nil {
		return err
	}
	if len(configs) != len(ids) {
		return echo.NewHTTPError(http.StatusBadRequest, "all selected models must exist")
	}
	for _, id := range ids {
		if configs[id].IsDefault {
			return echo.NewHTTPError(http.StatusBadRequest, "default models cannot be deleted in bulk")
		}
		mixtures, dependencyErr := h.mixturesUsingModel(ctx, id)
		if dependencyErr != nil {
			return dependencyErr
		}
		if len(mixtures) > 0 {
			return echo.NewHTTPError(http.StatusBadRequest, fmt.Sprintf("Model %s is used by mixtures: %s. Remove the dependency before deleting.", configs[id].Name, strings.Join(mixtures, ", ")))
		}
	}
	if checkOnly {
		return nil
	}
	if err := h.llmConfigRepo.DeleteBulk(ctx, ids); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	if h.workerSvc != nil {
		h.workerSvc.DispatchNext()
	}
	return nil
}

func decodeManagedTemperatureCapabilities(raw any) *managedTemperatureCapabilities {
	if raw == nil {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var caps *managedTemperatureCapabilities
	if json.Unmarshal(data, &caps) != nil {
		return nil
	}
	return caps
}

// Store only whether the discovered capability permits sending temperature.
// The user's value remains in LLMConfig.Temperature.
func applyManagedTemperature(c ownerForm, agent *models.LLMConfig, savedBody string) error {
	var previous map[string]any
	_ = json.Unmarshal([]byte(savedBody), &previous)
	supported, known := previous["_ov_temperature_supported"].(bool)
	switch c.FormValue("managed_temperature_state") {
	case "unsupported":
		supported, known = false, true
	case "supported":
		supported, known = true, true
		v, err := strconv.ParseFloat(c.FormValue("temperature"), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("invalid managed temperature")
		}
		agent.Temperature = v
	case "", "pending": // OAuth setup may precede discovery.
	default:
		return fmt.Errorf("invalid managed temperature state")
	}
	if known {
		body, _ := json.Marshal(map[string]any{"_ov_temperature_supported": supported})
		agent.ExtraBodyJSON = string(body)
	}
	return nil
}

func applyManagedCapabilities(c ownerForm, agent *models.LLMConfig) error {
	raw := strings.TrimSpace(c.FormValue("model_capabilities_json"))
	if raw == "" {
		var saved models.ModelCapabilities
		if json.Unmarshal([]byte(agent.ModelCapabilitiesJSON), &saved) != nil || saved.ModelID != agent.Model {
			agent.ModelCapabilitiesJSON = ""
		}
		return nil
	}
	if len(raw) > 8192 {
		return fmt.Errorf("model capabilities are too large")
	}
	var caps models.ModelCapabilities
	if json.Unmarshal([]byte(raw), &caps) != nil || caps.ModelID == "" || caps.ModelID != strings.TrimSpace(c.FormValue("model")) {
		return fmt.Errorf("invalid model capabilities for selected model")
	}
	if caps.Reasoning != nil {
		if len(caps.Reasoning.SupportedEfforts) > 32 {
			return fmt.Errorf("too many reasoning effort choices")
		}
		for _, effort := range caps.Reasoning.SupportedEfforts {
			if effort == "" || len(effort) > 64 || strings.ContainsAny(effort, ",\r\n") {
				return fmt.Errorf("invalid reasoning effort choice")
			}
		}
	}
	data, err := json.Marshal(caps)
	if err != nil {
		return err
	}
	agent.ModelCapabilitiesJSON = string(data)
	return nil
}
