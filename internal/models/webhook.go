package models

import "time"

// TaskOriginWebhook identifies tasks created by inbound webhooks.
const TaskOriginWebhook = "webhook"

// WebhookEndpoint represents a configured inbound webhook for a project.
type WebhookEndpoint struct {
	RouteRevision      int64               `json:"-"`
	AgentDefinitionID  *string             `json:"agent_definition_id"`
	TaskDefaults       WebhookTaskDefaults `json:"task_defaults"`
	RunAsUserID        string              `json:"run_as_user_id"`
	ID                 string              `json:"id"`
	ProjectID          string              `json:"project_id"`
	Name               string              `json:"name"`
	Enabled            bool                `json:"enabled"`
	PathToken          string              `json:"path_token" remote:"raw,manage"`
	ReplaceSecret      bool                `json:"-"` // Explicit opt-in so ordinary updates never restore a stale secret.
	Secret             string              `json:"secret" remote:"raw,manage"`
	SystemInstructions string              `json:"system_instructions"`
	TitleTemplate      string              `json:"title_template"`
	PromptTemplate     string              `json:"prompt_template"`
	DefaultPriority    int                 `json:"default_priority"`
	GitAutoAction      string              `json:"git_auto_action"`
	MergeTargetBranch  string              `json:"merge_target_branch"`
	CreatedAt          time.Time           `json:"created_at"`
	UpdatedAt          time.Time           `json:"updated_at"`
}

// TaskAgentAssignment stores a multi-agent assignment on a task for future execution.
type TaskAgentAssignment struct {
	TaskID            string `json:"task_id"`
	AgentDefinitionID string `json:"agent_definition_id"`
	Position          int    `json:"position"`
}

// WebhookTaskDefaults are supplied by the endpoint owner, never the sender.
type WebhookTaskDefaults struct {
	DelegateWorkers bool                `json:"delegate_workers,omitempty"`
	Category        TaskCategory        `json:"category,omitempty"`
	Goal            string              `json:"goal,omitempty"`
	Tag             TaskTag             `json:"tag,omitempty"`
	AgentID         string              `json:"agent_id,omitempty"`
	AutoPRTargetURL *string             `json:"auto_pr_target_url,omitempty"` // Nil inherits, empty selects the project repository.
	GitAutoTrigger  string              `json:"git_auto_trigger,omitempty"`
	Swarm           *SwarmCreateOptions `json:"swarm,omitempty"`
}
