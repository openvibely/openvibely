package models

// ChannelAccess never includes credentials. Both revisions fence a stale editor.
type ChannelAccess struct {
	ID, Provider, Name           string
	Active, Default, Enabled     bool
	Revision, ConnectionRevision int64
	Routes                       []ChannelRule
}

type ChannelRule struct {
	// Empty source matches any authorized input without a more specific rule.
	Source, Destination         string
	Title, Prompt, Instructions string
	Priority                    int
	Agent                       string
	Defaults                    WebhookTaskDefaults
	Auto, Branch                string
	// An explicit picker edit. Only the resolved TaskDefaults value is persisted.
	AutoPRTarget string `json:"AutoPRTarget,omitempty"`
}

func (r ChannelRule) Apply(w *WebhookEndpoint) {
	w.TitleTemplate, w.PromptTemplate, w.SystemInstructions = r.Title, r.Prompt, r.Instructions
	w.DefaultPriority, w.TaskDefaults = r.Priority, r.Defaults
	w.AgentDefinitionID = nil
	if r.Agent != "" {
		w.AgentDefinitionID = &r.Agent
	}
	w.GitAutoAction, w.MergeTargetBranch = r.Auto, r.Branch
	if w.GitAutoAction == "" {
		w.GitAutoAction = GitOff
	}
}
