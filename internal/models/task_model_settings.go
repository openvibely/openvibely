package models

// TaskModelSettings is a credential-free projection of the selected configuration
// and the task's overrides. Empty overrides retain the configuration defaults.
type TaskModelSettings struct {
	ProjectID   string
	Config      LLMConfig
	Effort      string
	ServiceTier string
}

// TaskModelSnapshot identifies the saved task settings before an unsuccessful edit.
// AgentID is the resolved configuration ID, including for a project default.
type TaskModelSnapshot struct {
	AgentID     string
	Effort      string
	ServiceTier string
}
