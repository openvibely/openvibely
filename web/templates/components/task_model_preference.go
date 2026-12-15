package components

import (
	"context"

	"github.com/openvibely/openvibely/internal/models"
)

// TaskModelPreference is a starting choice for new tasks, never a task override.
type TaskModelPreference struct {
	AgentID  string `json:"agent_id"`
	Effort   string `json:"reasoning_effort"`
	Tier     string `json:"service_tier"`
	ModelKey string `json:"model_key"`
}

type taskModelPreferenceKey struct{}

func WithTaskModelPreference(ctx context.Context, pref TaskModelPreference, agents []models.LLMConfig, defaultID string) context.Context {
	// Validate against the same catalog that the picker will display. Hidden
	// providers may be retained for drafts, but cannot seed new selections.
	var selected models.LLMConfig
	switch pref.AgentID {
	case "auto":
	case "", "default":
		pref.AgentID = "default"
		selected = pickerDefaultAgent(agents, defaultID)
	default:
		for _, a := range agents {
			if a.ID == pref.AgentID && (a.ProviderConnectionID == "" || a.DiscoveryVisible) && a.Model != "pending-discovery" {
				selected = a
				break
			}
		}
		if selected.ID == "" {
			pref = TaskModelPreference{AgentID: "default", Tier: pref.Tier}
			selected = pickerDefaultAgent(agents, defaultID)
		}
	}
	if selected.ID == "" || pref.ModelKey != selected.ID+":"+selected.Model {
		pref.Effort = ""
	} else {
		if !models.ValidConversationEffort(selected, pref.Effort) {
			pref.Effort = ""
		}
	}
	if selected.ID == "" || !models.ValidServiceTier(selected, pref.Tier) {
		pref.Tier = ""
	}
	return context.WithValue(ctx, taskModelPreferenceKey{}, pref)
}

func NewTaskModel(ctx context.Context) TaskModelPreference {
	p, ok := ctx.Value(taskModelPreferenceKey{}).(TaskModelPreference)
	if !ok {
		return TaskModelPreference{AgentID: "default"}
	}
	return p
}
