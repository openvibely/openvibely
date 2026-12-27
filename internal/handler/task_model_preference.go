package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/components"
)

// UI settings are scoped to the signed-in user. Keep a separate choice for
// each saved server, including before a destination project is selected.
func taskModelKey(server string) string {
	if server == "" {
		server = "local"
	}
	return "ui.task_model." + server
}

type taskModelSetting struct {
	Server string `json:"server"`
	Update string `json:"update"`
	components.TaskModelPreference
}

func (h *Handler) saveTaskModelPreference(ctx context.Context, setting taskModelSetting) error {
	server, p := setting.Server, setting.TaskModelPreference
	if server == "local" {
		server = ""
	} else if !validServerID(server) {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid server")
	}
	var selection, effort, tier bool
	switch setting.Update {
	case "", "both":
		selection, effort, tier = true, true, true
	case "model":
		selection = true
	case "tier":
		tier = true
	case "effort":
		effort = true
	case "options":
		effort, tier = true, true
	default:
		return echo.NewHTTPError(http.StatusBadRequest, "invalid preference update")
	}
	return h.writeTaskModelPreference(ctx, server, p, selection, effort, tier)
}

func (h *Handler) writeTaskModelPreference(ctx context.Context, server string, p components.TaskModelPreference, selection, effort, tier bool) error {
	owner, _ := remoteid.ServerOf(p.AgentID)
	if p.AgentID != "auto" && p.AgentID != "default" && owner != server {
		return echo.NewHTTPError(http.StatusBadRequest, "model belongs to a different server")
	}
	if len(p.AgentID) > 256 || !isSafeUIPreferenceValue(p.AgentID) ||
		len(p.ModelKey) > 1024 || len(p.Effort) > 32 ||
		(p.Tier != "" && p.Tier != "default" && p.Tier != "priority") {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid task model preference")
	}
	if !selection && !effort && !tier || h.settingsRepo == nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid preference update")
	}
	if err := h.settingsRepo.SetMany(ctx, taskPreferenceValues(server, p, selection, effort, tier)); err != nil {
		return err
	}
	h.taskPreferences.notify(remote.SessionOwner(ctx), server)
	return nil
}

// Separate keys let independent slider and Fast edits commit atomically with a
// task without reading or replacing settings for another model or control.
func taskOptionKey(server, modelKey string) string {
	return fmt.Sprintf("%s.options.%x", taskModelKey(server), sha256.Sum256([]byte(modelKey)))
}

func taskPreferenceValues(server string, p components.TaskModelPreference, selection, effort, tier bool) map[string]string {
	values := map[string]string{}
	if selection {
		data, _ := json.Marshal(components.TaskModelPreference{AgentID: p.AgentID})
		values[taskModelKey(server)] = string(data)
	}
	if p.ModelKey != "" && p.AgentID != "auto" {
		key := taskOptionKey(server, p.ModelKey)
		if effort {
			values[key+".effort"] = p.Effort
		}
		if tier {
			values[key+".tier"] = p.Tier
		}
	}
	return values
}

func (h *Handler) taskModelPreferences(ctx context.Context, server string, agents []models.LLMConfig) (string, string) {
	key := taskModelKey(server)
	keys := []string{key, key + ".tier"}
	optionKeys := make(map[string]string, len(agents))
	for _, a := range agents {
		id := a.ID + ":" + a.Model
		k := taskOptionKey(server, id)
		optionKeys[id] = k
		keys = append(keys, k+".effort", k+".tier")
	}
	var pref components.TaskModelPreference
	settings := map[string]components.TaskModelPreference{}
	if h.settingsRepo != nil {
		values, err := h.settingsRepo.GetMany(ctx, keys)
		if err != nil {
			applog.Debugf("[handler] could not read task model preference: %v", err)
		} else {
			if raw := values[key]; raw != "" && json.Unmarshal([]byte(raw), &pref) != nil {
				pref = components.TaskModelPreference{}
			}
			for _, a := range agents {
				id := a.ID + ":" + a.Model
				// Import the old single-model preference only for its original model.
				k := optionKeys[id]
				effort, ok := values[k+".effort"]
				if !ok && id == pref.ModelKey {
					effort = pref.Effort
				}
				tier, ok := values[k+".tier"]
				if !ok && id == pref.ModelKey {
					tier = values[key+".tier"]
				}
				if !models.ValidConversationEffort(a, effort) {
					effort = ""
				}
				if !models.ValidServiceTier(a, tier) {
					tier = ""
				}
				if effort != "" || tier != "" {
					settings[id] = components.TaskModelPreference{Effort: effort, Tier: tier}
				}
			}
		}
	}
	data, _ := json.Marshal(settings)
	if pref.AgentID == models.TaskModelAuto {
		return pref.AgentID, string(data)
	}
	// A hidden model may be retained for a saved draft but cannot seed a fresh one.
	for _, a := range agents {
		if a.ID == pref.AgentID && (a.ProviderConnectionID == "" || a.DiscoveryVisible) && a.Model != "pending-discovery" {
			return a.ID, string(data)
		}
	}
	return "default", string(data)
}

func (req conversationModelRequest) remembers() bool {
	return req.RememberModel || req.RememberTier || req.RememberEffort
}

func (req conversationModelRequest) taskPreferences(server, resolvedID, model string) map[string]string {
	if !req.remembers() {
		return nil
	}
	p := components.TaskModelPreference{AgentID: req.AgentID, Effort: req.Effort, Tier: req.Tier}
	if req.RememberedEffort != nil {
		p.Effort = *req.RememberedEffort
	}
	if resolvedID != "" {
		p.ModelKey = resolvedID + ":" + model
	}
	return taskPreferenceValues(server, p, req.RememberModel, req.RememberEffort, req.RememberTier)
}

// Runs on the server that owns the task, after remote routing has stripped IDs.
func (h *Handler) saveConversationTaskModel(ctx context.Context, task *models.Task, agent *models.LLMConfig, req conversationModelRequest) error {
	var id, model string
	if agent != nil {
		id, model = agent.ID, agent.Model
	}
	prefs := req.taskPreferences("", id, model)
	choice := req.AgentID
	if task.SwarmRole != models.SwarmRoleNone || (choice == models.TaskModelDefault && task.ModelChoice() != models.TaskModelDefault) {
		choice = id
		if agent == nil && task.SwarmRole == models.SwarmRoleParent {
			choice = models.TaskModelAuto
		}
	}
	if choice == task.ModelChoice() && req.Previous == nil {
		choice = ""
	}
	if local, ok := h.taskRepo.(persistence.TaskModelSaver); ok {
		err := local.SaveTaskModel(ctx, task.ID, agent, req.Effort, req.Tier, choice, prefs, req.Previous)
		if errors.Is(err, persistence.ErrTaskModelConflict) {
			return statusErr(http.StatusConflict, err.Error())
		}
		return err
	}
	// A store without atomic comparison cannot safely replay a save.
	if req.Previous != nil {
		return nil
	}
	if agent != nil {
		if err := h.taskRepo.SetModelOverrides(ctx, task.ID, *agent, &req.Effort, &req.Tier); err != nil {
			return err
		}
	}
	if choice != "" {
		if err := h.taskRepo.UpdateAgentID(ctx, task.ID, choice); err != nil {
			return err
		}
	}
	if len(prefs) > 0 {
		return h.settingsRepo.SetMany(ctx, prefs)
	}
	return nil
}
