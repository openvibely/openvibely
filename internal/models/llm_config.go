package models

import (
	"math"
	"strings"
	"time"
)

// MaxWorkerTimeoutSeconds is the largest whole-second timeout that fits in a time.Duration.
const MaxWorkerTimeoutSeconds = math.MaxInt64 / int64(time.Second)

type LLMProvider string

const (
	ProviderAnthropic        LLMProvider = "anthropic"
	ProviderOpenAI           LLMProvider = "openai"
	ProviderOpenAICompatible LLMProvider = "openai_compatible"
	ProviderOllama           LLMProvider = "ollama"
	ProviderGemini           LLMProvider = "gemini"
	ProviderMixture          LLMProvider = "mixture"
	ProviderTest             LLMProvider = "test"
)

// AuthMethod controls how configs authenticate.
type AuthMethod string

const (
	AuthMethodOAuth  AuthMethod = "oauth"   // Use OAuth tokens (Claude Max or OpenAI)
	AuthMethodAPIKey AuthMethod = "api_key" // Use API key directly (OpenAI)
)

type OAuthConnection struct {
	ID                  string      `json:"id"`
	Provider            LLMProvider `json:"provider"`
	Name                string      `json:"name"`
	AccessToken         string      `json:"-" remote:"-"`
	RefreshToken        string      `json:"-" remote:"-"`
	ExpiresAt           int64       `json:"oauth_expires_at,omitempty"`
	AccountID           string      `json:"-"`
	AccountType         string      `json:"account_type,omitempty"`
	ProviderDisplayName string      `json:"-"`
	PrincipalHash       string      `json:"-"`
	PrincipalVerified   bool        `json:"-"`
	NeedsReauth         bool        `json:"oauth_needs_reauth,omitempty"`
	Revision            int64       `json:"-"`
	LinkedModels        int         `json:"linked_models"`
	CreatedAt           time.Time   `json:"created_at"`
	UpdatedAt           time.Time   `json:"updated_at"`
}

// OAuthCredentialSnapshot detects both reauthorization and token refresh changes.
type OAuthCredentialSnapshot struct {
	Revision    int64
	Fingerprint [32]byte
}

// PendingModelOAuth holds an unsaved authorization and immutable credential
// snapshots observed before sign-in.
type PendingModelOAuth struct {
	OAuthConnection
	ObservedCredentials map[string]OAuthCredentialSnapshot
}

type LLMConfig struct {
	DiscoveryRevision      int64  `json:"discovery_revision,omitempty"`
	DiscoveryVisible       bool   `json:"discovery_visible"`
	ProviderConnectionID   string `json:"provider_connection_id,omitempty"`
	ProviderConnectionName string `json:"provider_connection_name,omitempty"`
	DiscoveredModelJSON    string `json:"discovered_model_json,omitempty" remote:"raw"`
	// RemoteOAuthConnected reports owner status without exposing credentials. It is not persisted.
	RemoteOAuthConnected *bool `json:"remote_oauth_connected,omitempty"`
	// PendingOAuthConnection is an in-memory authorization applied atomically with an explicit model save.
	PendingOAuthConnection *PendingModelOAuth      `json:"-"`
	PendingProviderCatalog *PendingProviderCatalog `json:"-" remote:"-"`

	ID              string      `json:"id"`
	Name            string      `json:"name"`
	Provider        LLMProvider `json:"provider"`
	Model           string      `json:"model"`
	ReasoningEffort string      `json:"reasoning_effort,omitempty"`
	ServiceTier     string      `json:"service_tier,omitempty"`
	APIKey          string      `json:"-" remote:"-"`
	MaxTokens       int         `json:"max_tokens"`
	Temperature     float64     `json:"temperature"`
	IsDefault       bool        `json:"is_default"`
	CreatedAt       time.Time   `json:"created_at"`
	UpdatedAt       time.Time   `json:"updated_at"`

	// OAuth fields (used when AuthMethod=oauth for Claude Max or OpenAI)
	AuthMethod               AuthMethod `json:"auth_method"`
	OAuthAccessToken         string     `json:"-" remote:"-"` // Never serialized
	OAuthRefreshToken        string     `json:"-" remote:"-"` // Never serialized
	OAuthExpiresAt           int64      `json:"oauth_expires_at,omitempty"`
	OAuthAccountID           string     `json:"-"` // ChatGPT workspace/account id for OpenAI OAuth
	OAuthNeedsReauth         bool       `json:"oauth_needs_reauth,omitempty"`
	OAuthConnectionID        string     `json:"oauth_connection_id,omitempty"`
	OAuthConnectionName      string     `json:"-"`
	OAuthProviderDisplayName string     `json:"-"`

	// Per-model worker pool configuration
	MaxWorkers    int `json:"max_workers"`    // 0 = use global default; positive values have no product-level maximum
	WorkerTimeout int `json:"worker_timeout"` // Inactivity timeout; 0 = use global default (seconds)

	// Configurable OAuth endpoints (used for OpenAI OAuth; Claude Max uses hardcoded endpoints)
	OAuthClientID     string `json:"-"`            // Never serialized
	OAuthClientSecret string `json:"-" remote:"-"` // Never serialized
	OAuthAuthorizeURL string `json:"oauth_authorize_url,omitempty"`
	OAuthTokenURL     string `json:"oauth_token_url,omitempty"`
	OAuthScopes       string `json:"oauth_scopes,omitempty"`

	// Ollama-specific fields
	OllamaBaseURL string `json:"ollama_base_url,omitempty"` // e.g. "http://localhost:11434"

	// Provider-neutral endpoint fields used by OpenAI-compatible Chat Completions.
	BaseURL                 string `json:"base_url,omitempty"`
	Transport               string `json:"transport,omitempty"`
	PresetSlug              string `json:"preset_slug,omitempty"`
	ModelsURL               string `json:"models_url,omitempty"`
	AuthHeaderName          string `json:"auth_header_name,omitempty"`
	AuthHeaderValuePrefix   string `json:"auth_header_value_prefix,omitempty"`
	ExtraHeadersJSON        string `json:"-" remote:"-"`
	ModelCapabilitiesJSON   string `json:"model_capabilities_json,omitempty"`
	ExtraBodyJSON           string `json:"extra_body_json,omitempty"`
	DefaultMaxTokens        int    `json:"default_max_tokens,omitempty"`
	ContextWindow           int    `json:"context_window,omitempty"`
	CompactionThreshold     int    `json:"compaction_threshold,omitempty"`
	ProviderContextWindow   int    `json:"provider_context_window,omitempty"`
	ProviderMaxOutputTokens int    `json:"provider_max_output_tokens,omitempty"`
	DisableNativeCompaction bool   `json:"-"`
	ForceNativeCompaction   bool   `json:"-"`
	TokenExchangeFormat     string `json:"token_exchange_format,omitempty"`
	TokenRefreshFormat      string `json:"token_refresh_format,omitempty"`
	CustomAuthConfigJSON    string `json:"-" remote:"-"`
	CustomAuthStateJSON     string `json:"-" remote:"-"`
	OAuthConfigRevision     int64  `json:"-"`
	MixtureConfigJSON       string `json:"mixture_config_json,omitempty"`

	// Bounded Models-page summary fields populated by the compact card query.
	MixtureAggregatorID    string `json:"-"`
	MixtureAggregatorLabel string `json:"-"`
	MixtureReferenceCount  int    `json:"-"`

	// Auto-start configuration
	AutoStartTasks bool `json:"auto_start_tasks"` // When enabled, tasks created with this model start immediately
}

// ModelSupportsTemperature reports whether the provider/model pair accepts a
// configurable sampling temperature.
func ModelSupportsTemperature(provider LLMProvider, model string) bool {
	normalizedModel := strings.ToLower(strings.TrimSpace(model))
	switch provider {
	case ProviderMixture:
		return false
	case ProviderOpenAI, ProviderAnthropic, ProviderGemini:
		if spec, ok := LookupModel(provider, normalizedModel); ok {
			return spec.SupportsTemperature
		}
		return true
	case ProviderOpenAICompatible:
		return !strings.HasPrefix(normalizedModel, "kimi-")
	default:
		return true
	}
}

// IsOAuth returns true if this config uses OAuth authentication.
func (c *LLMConfig) IsOAuth() bool {
	return c.AuthMethod == AuthMethodOAuth &&
		(c.Provider == ProviderAnthropic || c.Provider == ProviderOpenAI || c.Provider == ProviderOpenAICompatible || c.Provider == ProviderGemini)
}

// IsAnthropicAPIKey returns true if this is an Anthropic config using API key authentication.
func (c *LLMConfig) IsAnthropicAPIKey() bool {
	return c.Provider == ProviderAnthropic && (c.AuthMethod == AuthMethodAPIKey || c.APIKey != "")
}

// HasValidOAuthToken returns true if the OAuth token is present and not expired.
func (c *LLMConfig) HasValidOAuthToken() bool {
	if !c.IsOAuth() || c.OAuthAccessToken == "" || c.OAuthNeedsReauth {
		return false
	}
	if c.OAuthExpiresAt == 0 {
		return c.Provider == ProviderOpenAICompatible
	}
	return c.OAuthExpiresAt > time.Now().UnixMilli()
}

// IsOpenAIOAuth returns true if this is an OpenAI config using OAuth authentication.
func (c *LLMConfig) IsOpenAIOAuth() bool {
	return c.Provider == ProviderOpenAI && c.AuthMethod == AuthMethodOAuth
}

// IsOpenAIAPIKey returns true if this is an OpenAI config using API key authentication.
func (c *LLMConfig) IsOpenAIAPIKey() bool {
	return c.Provider == ProviderOpenAI && c.AuthMethod == AuthMethodAPIKey
}

// IsOpenAICompatibleAPIKey returns true if this config uses an OpenAI-compatible Chat Completions endpoint.
func (c *LLMConfig) IsOpenAICompatibleAPIKey() bool {
	return c.Provider == ProviderOpenAICompatible && c.AuthMethod == AuthMethodAPIKey
}

// IsCallableMixtureSlot returns true when this config can be used as a non-mixture
// aggregator/reference slot. Reference calls use direct no-tools requests, so
// CLI-backed provider rows are intentionally excluded.
func (c *LLMConfig) IsCallableMixtureSlot() bool {
	switch c.Provider {
	case ProviderOpenAI:
		return c.SupportedForConnection() && (c.IsOpenAIAPIKey() || c.IsOpenAIOAuth())
	case ProviderAnthropic:
		return c.SupportedForConnection() && (c.IsAnthropicAPIKey() || c.IsOAuth())
	case ProviderOpenAICompatible:
		return c.IsOpenAICompatibleAPIKey() || c.IsOAuth()
	case ProviderGemini:
		return c.SupportedForConnection() && (c.AuthMethod == AuthMethodAPIKey || c.IsOAuth())
	case ProviderOllama, ProviderTest:
		return true
	default:
		return false
	}
}

// GetTransport returns the API transport for generic provider configs.
func (c *LLMConfig) GetTransport() string {
	if strings.TrimSpace(c.Transport) != "" {
		return strings.TrimSpace(c.Transport)
	}
	if c.Provider == ProviderOpenAICompatible {
		return "chat_completions"
	}
	return ""
}

// GetAuthHeaderName returns the inference auth header name.
func (c *LLMConfig) GetAuthHeaderName() string {
	if strings.TrimSpace(c.AuthHeaderName) != "" {
		return strings.TrimSpace(c.AuthHeaderName)
	}
	return "Authorization"
}

// GetAuthHeaderValuePrefix returns the inference auth header value prefix.
func (c *LLMConfig) GetAuthHeaderValuePrefix() string {
	if c.AuthHeaderValuePrefix != "" {
		return c.AuthHeaderValuePrefix
	}
	// A configured header name with an empty prefix intentionally requests a
	// raw API-key value. Legacy rows have both fields empty and retain Bearer.
	if strings.TrimSpace(c.AuthHeaderName) != "" {
		return ""
	}
	return "Bearer "
}

// GetDefaultMaxTokens returns the configured provider output cap or fallback.
func (c *LLMConfig) GetDefaultMaxTokens(fallback int) int {
	if c.DefaultMaxTokens > 0 {
		return c.DefaultMaxTokens
	}
	return fallback
}

// IsManagedGuest identifies the server-owned guest bearer. It uses the existing
// credential storage, but never participates in OAuth refresh or shared accounts.
func (c LLMConfig) IsManagedGuest() bool {
	return c.Provider == ProviderOpenAICompatible && c.PresetSlug == "openvibely" && c.AuthMethod == AuthMethodOAuth && c.OAuthScopes == "openvibely:guest"
}

// SupportsSharedOAuth limits shared credentials to built-in, trusted providers.
func (c LLMConfig) SupportsSharedOAuth() bool {
	if c.IsManagedGuest() {
		return false
	}
	return c.Provider == ProviderOpenAI || c.Provider == ProviderAnthropic || c.Provider == ProviderGemini ||
		(c.Provider == ProviderOpenAICompatible && c.PresetSlug == "openvibely" && c.BaseURL == "https://openvibely.ai/inference/v1")
}
