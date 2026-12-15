package components

import (
	"context"
	"encoding/json"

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

type taskOptionsKey struct{}
type taskSelectionKey struct{}

func WithTaskSelection(ctx context.Context, settings TaskModelPreference) context.Context {
	return context.WithValue(ctx, taskSelectionKey{}, settings)
}

func WithTaskModelPreference(ctx context.Context, pref TaskModelPreference, agents []models.LLMConfig, defaultID string) context.Context {
	options := map[string]TaskModelPreference{}
	if pref.ModelKey != "" {
		options[pref.ModelKey] = pref
	}
	return WithTaskModelOptions(ctx, pref, agents, defaultID, options)
}

func WithTaskModelOptions(ctx context.Context, pref TaskModelPreference, agents []models.LLMConfig, defaultID string, options map[string]TaskModelPreference) context.Context {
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
			pref = TaskModelPreference{AgentID: "default"}
			selected = pickerDefaultAgent(agents, defaultID)
		}
	}
	setting := options[selected.ID+":"+selected.Model]
	pref.Effort, pref.Tier = setting.Effort, setting.Tier
	data, _ := json.Marshal(options)
	ctx = context.WithValue(ctx, taskOptionsKey{}, string(data))
	return context.WithValue(ctx, taskModelPreferenceKey{}, pref)
}

func NewTaskModel(ctx context.Context) TaskModelPreference {
	p, ok := ctx.Value(taskModelPreferenceKey{}).(TaskModelPreference)
	if !ok {
		return TaskModelPreference{AgentID: "default"}
	}
	return p
}

func TaskOptionsJSON(ctx context.Context) string {
	data, _ := ctx.Value(taskOptionsKey{}).(string)
	return data
}
