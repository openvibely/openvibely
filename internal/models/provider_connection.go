package models

import "time"

// ProviderConnection is a named account or local endpoint. ConfigID identifies
// its credential-bearing configuration; model configurations remain stable so
// existing task, conversation and favorite references survive migration.
type ProviderConnection struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	ConfigID      string            `json:"config_id"`
	Provider      LLMProvider       `json:"provider"`
	AuthMethod    AuthMethod        `json:"auth_method"`
	PresetSlug    string            `json:"preset_slug,omitempty"`
	Catalog       []DiscoveredModel `json:"catalog" remote:"raw"`
	CatalogSource string            `json:"catalog_source"`
	FetchedAt     *time.Time        `json:"fetched_at,omitempty"`
	LastError     string            `json:"last_error,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
}

// DiscoveredModel contains provider facts, not credentials or provider prompts.
// Nil capabilities mean unknown, not unsupported. App transport restrictions
// are applied separately when constructing a runnable configuration.
type DiscoveredModel struct {
	EffortModels              map[string]string  `json:"effort_models,omitempty" remote:"raw"`
	ManagedCapabilities       *ModelCapabilities `json:"managed_capabilities,omitempty"`
	ID                        string             `json:"id" remote:"raw"`
	Name                      string             `json:"name"`
	Description               string             `json:"description,omitempty"`
	Visible                   bool               `json:"visible"`
	ContextWindow             int                `json:"context_window,omitempty"`
	MaxContextWindow          int                `json:"max_context_window,omitempty"`
	MaxOutputTokens           int                `json:"max_output_tokens,omitempty"`
	ReasoningEfforts          []string           `json:"reasoning_efforts,omitempty"`
	DefaultEffort             string             `json:"default_effort,omitempty"`
	InputModalities           []string           `json:"input_modalities,omitempty"`
	ServiceTiers              []string           `json:"service_tiers,omitempty"`
	SupportsThinking          *bool              `json:"supports_thinking,omitempty"`
	SupportsAdaptiveThinking  *bool              `json:"supports_adaptive_thinking,omitempty"`
	CanDisableThinking        *bool              `json:"can_disable_thinking,omitempty"`
	SupportsTemperature       *bool              `json:"supports_temperature,omitempty"`
	SupportsSearch            *bool              `json:"supports_search,omitempty"`
	SupportsCompaction        *bool              `json:"supports_compaction,omitempty"`
	SupportsStructuredOutputs *bool              `json:"supports_structured_outputs,omitempty"`
	SupportsParallelTools     *bool              `json:"supports_parallel_tools,omitempty"`
	Lifecycle                 string             `json:"lifecycle,omitempty"`
	MinimumClientVersion      string             `json:"minimum_client_version,omitempty"`
}
