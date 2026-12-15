package handler

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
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

func (h *Handler) saveTaskModelPreference(c echo.Context, setting taskModelSetting) error {
	server, p := setting.Server, setting.TaskModelPreference
	if server == "local" {
		server = ""
	} else if !validServerID(server) {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid server")
	}
	owner, _ := remoteid.ServerOf(p.AgentID)
	if p.AgentID != "auto" && p.AgentID != "default" && owner != server {
		return echo.NewHTTPError(http.StatusBadRequest, "model belongs to a different server")
	}
	if len(p.AgentID) > 256 || !isSafeUIPreferenceValue(p.AgentID) ||
		len(p.ModelKey) > 1024 || len(p.Effort) > 32 ||
		(p.Tier != "" && p.Tier != "default" && p.Tier != "priority") {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid task model preference")
	}
	if setting.Update != "" && setting.Update != "model" && setting.Update != "tier" && setting.Update != "both" {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid preference update")
	}
	return h.settingsRepo.SetMany(c.Request().Context(), taskPreferenceValues(server, p, setting.Update != "tier", setting.Update != "model"))
}

// Fast mode follows the user across supported models. Changing it in an old
// conversation must not also select that conversation's model or effort.
func taskPreferenceValues(server string, p components.TaskModelPreference, model, tier bool) map[string]string {
	key := taskModelKey(server)
	values := make(map[string]string)
	if tier {
		values[key+".tier"] = p.Tier
	}
	if model {
		p.Tier = ""
		data, _ := json.Marshal(p) // string fields only
		values[key] = string(data)
	}
	return values
}

func (h *Handler) includeTaskModelPreference(c echo.Context, server string, agents []models.LLMConfig, defaultID string) {
	var pref components.TaskModelPreference
	ctx := c.Request().Context()
	if h.settingsRepo != nil {
		key := taskModelKey(server)
		values, err := h.settingsRepo.GetMany(ctx, []string{key, key + ".tier"})
		if err != nil {
			applog.Debugf("[handler] could not read task model preference: %v", err)
		} else {
			if raw := values[key]; raw != "" && json.Unmarshal([]byte(raw), &pref) != nil {
				pref = components.TaskModelPreference{}
			}
			if tier, ok := values[key+".tier"]; ok {
				pref.Tier = tier
			}
		}
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	c.SetRequest(c.Request().WithContext(components.WithTaskModelPreference(ctx, pref, agents, defaultID)))
}

func (req conversationModelRequest) taskPreferences(server, resolvedID, model string) map[string]string {
	if !req.RememberModel && !req.RememberTier {
		return nil
	}
	p := components.TaskModelPreference{AgentID: req.AgentID, Effort: req.Effort, Tier: req.Tier}
	if req.RememberedEffort != nil {
		p.Effort = *req.RememberedEffort
	}
	if resolvedID != "" {
		p.ModelKey = resolvedID + ":" + model
	}
	return taskPreferenceValues(server, p, req.RememberModel, req.RememberTier)
}

// Runs on the server that owns the task, after remote routing has stripped IDs.
func (h *Handler) saveConversationTaskModel(ctx context.Context, task *models.Task, agent *models.LLMConfig, req conversationModelRequest) error {
	var id, model string
	if agent != nil {
		id, model = agent.ID, agent.Model
	}
	prefs := req.taskPreferences("", id, model)
	updateAgent := task.SwarmRole == models.SwarmRoleParent
	if agent != nil {
		updateAgent = task.AgentID == nil || *task.AgentID != agent.ID
	}
	repo := h.taskRepo
	if routed, ok := repo.(interface{ Local() persistence.TaskStore }); ok {
		repo = routed.Local()
	}
	if local, ok := repo.(interface {
		SaveTaskModel(context.Context, string, *models.LLMConfig, string, string, bool, map[string]string) error
	}); ok {
		return local.SaveTaskModel(ctx, task.ID, agent, req.Effort, req.Tier, updateAgent, prefs)
	}
	if agent != nil {
		if err := h.taskRepo.SetModelOverrides(ctx, task.ID, *agent, &req.Effort, &req.Tier); err != nil {
			return err
		}
	}
	if updateAgent {
		if err := h.taskRepo.UpdateAgentID(ctx, task.ID, id); err != nil {
			return err
		}
	}
	if len(prefs) > 0 {
		return h.settingsRepo.SetMany(ctx, prefs)
	}
	return nil
}
