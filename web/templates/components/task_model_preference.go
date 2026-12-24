package components

import "context"

// TaskModelPreference is a starting choice for new tasks, never a task override.
type TaskModelPreference struct {
	AgentID  string `json:"agent_id"`
	Effort   string `json:"reasoning_effort"`
	Tier     string `json:"service_tier"`
	ModelKey string `json:"model_key"`
}

type taskSelectionKey struct{}

func WithTaskSelection(ctx context.Context, settings TaskModelPreference) context.Context {
	return context.WithValue(ctx, taskSelectionKey{}, settings)
}
