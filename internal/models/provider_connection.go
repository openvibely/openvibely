package models

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"
)

// ProviderConnection is a named account or local endpoint. ConfigID identifies
// its credential-bearing configuration; model configurations remain stable so
// existing task, conversation and favorite references survive migration.
type ProviderConnection struct {
	OrgID           string            `json:"-"` // Local catalog maintenance only.
	Builtin         bool              `json:"builtin,omitempty"`
	Guest           bool              `json:"guest,omitempty"`
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	NeedsReauth     bool              `json:"needs_reauth,omitempty"`
	AccountIdentity string            `json:"account_identity,omitempty"`
	ConfigID        string            `json:"config_id"`
	Provider        LLMProvider       `json:"provider"`
	AuthMethod      AuthMethod        `json:"auth_method"`
	PresetSlug      string            `json:"preset_slug,omitempty"`
	Catalog         []DiscoveredModel `json:"catalog" remote:"raw"`
	CatalogSource   string            `json:"catalog_source"`
	FetchedAt       *time.Time        `json:"fetched_at,omitempty"`
	LastError       string            `json:"last_error,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
}

// DiscoveredModel contains provider facts, not credentials or provider prompts.
// Nil capabilities mean unknown, not unsupported. App transport restrictions
// are applied separately when constructing a runnable configuration.
type DiscoveredModel struct {
	IsFree                    bool               `json:"is_free"`
	SupportsTools             *bool              `json:"supports_tools,omitempty"`
	EffortModels              map[string]string  `json:"effort_models,omitempty" remote:"raw"`
	ManagedCapabilities       *ModelCapabilities `json:"managed_capabilities,omitempty"`
	ID                        string             `json:"id" remote:"raw"`
	Name                      string             `json:"name"`
	Description               string             `json:"description,omitempty"`
	Visible                   bool               `json:"visible"`
	ContextWindow             int                `json:"context_window,omitempty"`
	MaxContextWindow          int                `json:"max_context_window,omitempty"`
	MaxOutputTokens           int                `json:"max_output_tokens,omitempty"`
	ReasoningEfforts          []string           `json:"reasoning_efforts"`
	DefaultEffort             string             `json:"default_effort,omitempty"`
	InputModalities           []string           `json:"input_modalities,omitempty"`
	ServiceTiers              []string           `json:"service_tiers"`
	SupportsThinking          *bool              `json:"supports_thinking,omitempty"`
	SupportsAdaptiveThinking  *bool              `json:"supports_adaptive_thinking,omitempty"`
	CanDisableThinking        *bool              `json:"can_disable_thinking,omitempty"`
	SupportsTemperature       *bool              `json:"supports_temperature,omitempty"`
	SupportsSearch            *bool              `json:"supports_search,omitempty"`
	SupportsCompaction        *bool              `json:"supports_compaction,omitempty"`
	SupportsStructuredOutputs *bool              `json:"supports_structured_outputs,omitempty"`
	SupportsParallelTools     *bool              `json:"supports_parallel_tools,omitempty"`
	Lifecycle                 string             `json:"lifecycle,omitempty"`
	RetirementID              string             `json:"retirement_id,omitempty"` // Local to one continuous retirement in saved model metadata.
	MinimumClientVersion      string             `json:"minimum_client_version,omitempty"`
}

// DiscoveryFingerprint binds a response to the exact credential and endpoint snapshot.
// It is never sent to the provider or persisted as model metadata.
func (c LLMConfig) DiscoveryFingerprint() string {
	raw, _ := json.Marshal([]any{c.DiscoveryRevision, c.ID, c.ProviderConnectionID, c.Provider, c.AuthMethod, c.APIKey, c.OAuthConnectionID, c.OAuthConfigRevision, c.OAuthAccountID, c.OAuthAccessToken, c.OAuthRefreshToken, c.OAuthNeedsReauth, c.BaseURL, c.ModelsURL, c.OllamaBaseURL, c.PresetSlug, c.Transport, c.AuthHeaderName, c.AuthHeaderValuePrefix, c.ExtraHeadersJSON, c.CustomAuthConfigJSON, c.CustomAuthStateJSON, c.OAuthClientID, c.OAuthClientSecret, c.OAuthAuthorizeURL, c.OAuthTokenURL, c.OAuthScopes})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
