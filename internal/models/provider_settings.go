package models

// ProviderModelSettings contains user overrides, never discovery facts or credentials.
type ProviderModelSettings struct {
	Thinking            string  `json:"thinking"`
	ID                  string  `json:"id"`
	Temperature         float64 `json:"temperature"`
	ContextWindow       int     `json:"context_window"`
	DefaultMaxTokens    int     `json:"default_max_tokens"`
	CompactionThreshold int     `json:"compaction_threshold"`
	ReasoningEffort     string  `json:"reasoning_effort"`
	ServiceTier         string  `json:"service_tier"`
	AutoStartTasks      bool    `json:"auto_start_tasks"`
	MaxWorkers          int     `json:"max_workers"`
	WorkerTimeout       int     `json:"worker_timeout"`
}

// PendingProviderCatalog is the server-discovered catalog staged during sign-in.
// Edits and DefaultID refer to provider model IDs until creation assigns row IDs.
type PendingProviderCatalog struct {
	Catalog   []DiscoveredModel
	Edits     []ProviderModelSettings
	DefaultID string
}
